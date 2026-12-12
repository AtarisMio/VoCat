package server

import (
	"context"
	"errors"
	"time"

	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/smsdecode"
	"vocat/internal/store"
)

type yakSMSRouter interface {
	SMSRoute(deviceID, pushRevision string) sipbridge.SMSRoute
	SendDeviceSMS(context.Context, sipbridge.SMSRoute, string, string) error
	AlertSMS(context.Context) error
}

// The global APNs token identifies a phone, not a SIP account. Keep only
// references to new messages until that specific account can receive them.
type yakSMSDispatcher struct {
	s             *Server
	router        yakSMSRouter
	cursor        int64
	revision      string
	initialized   bool
	nextAlert     time.Time
	alertFailures int
	removeID      int64
	paused        map[string]time.Time
	stalled       map[string]time.Time
	policy        store.YakSMSReplayPolicy
}

func newYakSMSDispatcher(s *Server, router yakSMSRouter) *yakSMSDispatcher {
	return &yakSMSDispatcher{s: s, router: router, cursor: s.store.StartupSMSMessageID(), policy: store.DefaultYakSMSReplayPolicy()}
}

func (s *Server) StartYakSMSNotifications(ctx context.Context, router yakSMSRouter) {
	if router == nil {
		return
	}
	d := newYakSMSDispatcher(s, router)
	go func() {
		var status smsNotificationCursor
		for ctx.Err() == nil {
			inserted := s.store.SMSInserted()
			if err := d.tick(ctx); err != nil && ctx.Err() == nil {
				status.logError(s, "yak-self-hosted", err)
			}
			if !s.waitYakSMS(ctx, d.interval(), inserted) {
				return
			}
		}
	}()
}

// Re-read the policy even when the previous poll interval was several
// minutes. Coalesce consecutive saves and never block the HTTP handler.
func (s *Server) wakeYakSMSReplay() {
	select {
	case s.yakSMSReplayWake <- struct{}{}:
	default:
	}
}

func (d *yakSMSDispatcher) interval() time.Duration {
	return time.Duration(d.policy.PollSeconds) * time.Second
}

func (s *Server) waitYakSMS(ctx context.Context, delay time.Duration, inserted <-chan struct{}) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	case <-s.yakSMSReplayWake:
	case <-inserted:
	}
	return true
}

func (d *yakSMSDispatcher) tick(ctx context.Context) error {
	db := d.s.store
	if !d.initialized {
		if err := db.EnsureYakSMSQueue(ctx); err != nil {
			return err
		}
	}
	policy, err := db.YakSMSReplayPolicy(ctx)
	if err != nil {
		return err
	}
	d.policy = policy
	revision, enabled, ready := "environment", true, true
	if settings := d.s.yakPushSettings; settings != nil {
		revision, enabled, ready = settings.SMSState()
	}
	// Never replay the archive to a newly configured phone.
	if !enabled || (d.initialized && d.revision != revision) {
		latest, err := db.LatestSMSMessageID(ctx)
		if err != nil {
			return err
		}
		d.cursor = latest
	}
	if !d.initialized || revision != d.revision {
		d.alertFailures = 0
		d.nextAlert = time.Time{}
		d.paused = make(map[string]time.Time)
		d.stalled = make(map[string]time.Time)
	}
	d.initialized, d.revision = true, revision
	if !enabled {
		return nil
	}
	if d.removeID != 0 {
		if err := db.RemoveYakSMS(ctx, d.removeID); err != nil {
			return err
		}
		d.removeID = 0
	}
	// Apply limits to the backlog, not a burst of new messages for an
	// online account. Fresh entries get an initial attempt before pruning.
	refs, err := db.PendingYakSMSWithPolicy(ctx, policy)
	if err != nil {
		return err
	}
	backlog := len(refs)
	messages, err := db.ListInboundSMSAfterID(ctx, d.cursor, 100)
	if err != nil {
		return err
	}
	for _, msg := range messages {
		// Use the original receiving device, not a display label, the first
		// account or the newest configuration sharing a hardware identifier.
		if yakSMSReady(msg) {
			route := d.router.SMSRoute(msg.DeviceID, revision)
			if route.Extension != "" {
				ref := store.YakSMSRef{ID: msg.ID, DeviceID: msg.DeviceID, Extension: route.Extension, Revision: route.Revision}
				if err := db.QueueYakSMS(ctx, ref); err == nil {
					refs = append(refs, ref)
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
		}
		d.cursor = msg.ID
	}
	if ready {
		err = d.flush(ctx, refs, backlog)
	}
	if len(refs) > backlog && len(refs) > policy.PerDeviceLimit {
		// Keep the configured per-device bound even during a relay outage.
		_, pruneErr := db.PendingYakSMSWithPolicy(ctx, policy)
		return errors.Join(err, pruneErr)
	}
	return err
}

func (d *yakSMSDispatcher) flush(ctx context.Context, refs []store.YakSMSRef, backlog int) error {
	db := d.s.store
	revision := d.revision
	// Limit a large backlog and pause only the affected extension. A
	// sleeping handset may still have a registration until the TLS flow dies.
	attempts := make(map[string]int)
	routes := make(map[string]sipbridge.SMSRoute)
	for ext, until := range d.paused {
		if !time.Now().Before(until) {
			delete(d.paused, ext)
		}
	}
	for ext, started := range d.stalled {
		if time.Since(started) >= 30*time.Second {
			delete(d.stalled, ext)
		}
	}
	var alertIDs []int64
	for i, ref := range refs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A concurrent save wakes the next tick. Do not send a backlog
		// using settings that have just been paused or restricted.
		if len(d.s.yakSMSReplayWake) > 0 {
			break
		}
		route, known := routes[ref.DeviceID]
		if !known {
			route = d.router.SMSRoute(ref.DeviceID, revision)
			routes[ref.DeviceID] = route
		}
		if route.Extension == ref.Extension && route.Revision == ref.Revision && ref.RetryAfterNS >= 0 {
			fresh := i >= backlog
			// Preserve order when a new SMS arrives during a large replay.
			// Without a backlog, live arrivals don't consume the replay quota.
			if d.policy.AutoReplay && attempts[ref.Extension] >= d.policy.BatchSize {
				continue
			}
			_, paused := d.paused[ref.Extension]
			stalledSince, stalled := d.stalled[ref.Extension]
			if stalled && route.RegisteredAt.After(stalledSince) {
				delete(d.stalled, ref.Extension)
				stalled = false
			}
			canDeliver := route.Registered && !paused && !stalled && (fresh || d.policy.AutoReplay)
			if ref.RetryAfterNS > 0 {
				canDeliver = canDeliver && d.policy.RetryUnconfirmed && route.RegisteredAt.After(time.Unix(0, ref.RetryAfterNS))
			}
			deliveryErr := endpoint.ErrMessageOffline
			if canDeliver {
				if !fresh {
					attempts[ref.Extension]++
				}
				deliveryErr = d.deliver(ctx, ref, route)
			}
			var deferred *endpoint.MessageDeferred
			switch {
			case deliveryErr == nil:
			case errors.Is(deliveryErr, sipbridge.ErrSMSNotReady):
				return nil
			case errors.As(deliveryErr, &deferred), errors.Is(deliveryErr, endpoint.ErrMessageOffline):
				if deferred != nil {
					d.paused[ref.Extension] = time.Now().Add(deferred.Delay)
				}
				if !ref.Alerted {
					alertIDs = append(alertIDs, ref.ID)
				}
				continue
			case errors.Is(deliveryErr, endpoint.ErrMessageUnconfirmed):
				if !ref.Alerted {
					alertIDs = append(alertIDs, ref.ID)
				}
				// A new registration can recover immediately. Do not keep
				// writing on the unresponsive connection in the meantime.
				d.stalled[ref.Extension] = time.Now()
				if d.policy.RetryUnconfirmed && ref.RetryAfterNS == 0 {
					// The guard was persisted before returning the error.
					continue
				}
			default:
				return deliveryErr
			}
		}
		// Don't resend a successful/uncertain write if the DB is briefly busy.
		d.removeID = ref.ID
		if err := db.RemoveYakSMS(ctx, ref.ID); err != nil {
			return err
		}
		d.removeID = 0
	}
	if len(alertIDs) == 0 || time.Now().Before(d.nextAlert) {
		return nil
	}
	// One generic lock-screen reminder per batch. A relay failure must not
	// block delivery to registered accounts or consume a queued SMS.
	if err := d.router.AlertSMS(yakpush.ContextWithSMSRevision(ctx, revision)); err != nil {
		d.alertFailures++
		d.nextAlert = time.Now().Add(smsNotificationRetryDelay(d.alertFailures))
		return err
	}
	d.alertFailures = 0
	for _, id := range alertIDs {
		if err := db.MarkYakSMSAlerted(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func yakSMSReady(msg store.SMSMessage) bool {
	if !smsMessageReadyToNotify(msg) {
		return false
	}
	_, voicemail := smsdecode.ParseVoicemail(msg.Body)
	return !voicemail
}

func (d *yakSMSDispatcher) deliver(ctx context.Context, ref store.YakSMSRef, route sipbridge.SMSRoute) error {
	msg, err := d.s.store.SMSMessage(ctx, ref.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if msg.DeviceID != ref.DeviceID || (msg.Direction != "inbound" && msg.Direction != "received") || !yakSMSReady(msg) {
		return nil
	}
	// Reserve the sole opt-in retry durably before the network write. After
	// a crash an outstanding claim is consumed, never sent a third time.
	db := d.s.store
	retry := ref.RetryAfterNS > 0
	if retry {
		if err := db.ClaimYakSMSRetry(ctx, ref.ID, ref.RetryAfterNS); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
	}
	started := time.Now().UnixNano()
	err = d.router.SendDeviceSMS(ctx, route, firstNonEmpty(msg.Peer, "anonymous"), smsdecode.Preview(msg.Body))
	if err == nil {
		return nil
	}
	if errors.Is(err, endpoint.ErrMessageOffline) || errors.Is(err, sipbridge.ErrSMSNotReady) {
		// These two outcomes guarantee that no write was attempted.
		if retry {
			if releaseErr := db.ReleaseYakSMSRetry(ctx, ref.ID, ref.RetryAfterNS); releaseErr != nil {
				return releaseErr
			}
		}
		return err
	}
	var deferred *endpoint.MessageDeferred
	if !retry && errors.As(err, &deferred) {
		return err
	}
	uncertain := errors.Is(err, endpoint.ErrMessageUnconfirmed)
	if d.s.logger != nil {
		d.s.logger.Warn("Yak SIP message not confirmed", "category", "sms", "sms_id", ref.ID, "unconfirmed", uncertain)
	}
	if uncertain {
		if !retry && d.policy.RetryUnconfirmed {
			if markErr := db.MarkYakSMSUnconfirmed(ctx, ref.ID, started); markErr != nil {
				// A persistence failure is not permission to repeat a write.
				d.removeID = ref.ID
				return markErr
			}
		}
		return err
	}
	return nil
}
