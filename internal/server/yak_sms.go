package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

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
	PreviewSMS(context.Context, sipbridge.SMSRoute, string, string) error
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
				if d.s.yakPushSettings.Multi() {
					targets, multi, err := d.s.yakPushSettings.AlertTargets(route.Extension)
					if err != nil {
						return err
					}
					snapshot, err := json.Marshal(targets)
					if err != nil {
						return err
					}
					ref.AlertTargets = string(snapshot)
					ref.AlertOnline = multi && len(targets) > 0
				}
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
	var alerts []store.YakSMSRef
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
		sameRoute := route.Extension == ref.Extension && route.Revision == ref.Revision
		if sameRoute && ref.RetryAfterNS < 0 && !ref.Alerted {
			alerts = append(alerts, ref)
			continue
		}
		if sameRoute && ref.RetryAfterNS >= 0 {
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
			case deliveryErr == nil, errors.Is(deliveryErr, errYakMessageRejected):
				// Only a successful one-device chat delivery replaces an alert.
				if (ref.AlertOnline || deliveryErr != nil) && !ref.Alerted {
					if err := db.MarkYakSMSAlertOnly(ctx, ref.ID); err != nil {
						d.removeID = ref.ID
						return err
					}
					ref.RetryAfterNS = -1
					alerts = append(alerts, ref)
					continue
				}
			case errors.Is(deliveryErr, sipbridge.ErrSMSNotReady):
				return nil
			case errors.As(deliveryErr, &deferred), errors.Is(deliveryErr, endpoint.ErrMessageOffline):
				if deferred != nil {
					d.paused[ref.Extension] = time.Now().Add(deferred.Delay)
				}
				if !ref.Alerted {
					alerts = append(alerts, ref)
				}
				continue
			case errors.Is(deliveryErr, endpoint.ErrMessageUnconfirmed):
				// A new registration can recover immediately. Do not keep
				// writing on the unresponsive connection in the meantime.
				d.stalled[ref.Extension] = time.Now()
				if !ref.Alerted {
					if !d.policy.RetryUnconfirmed || ref.RetryAfterNS != 0 {
						// Retain an alert-only reference until APNs accepts it.
						ref.RetryAfterNS = -1
					}
					alerts = append(alerts, ref)
					continue
				}
				if d.policy.RetryUnconfirmed && ref.RetryAfterNS == 0 {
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
	if len(alerts) == 0 || time.Now().Before(d.nextAlert) {
		return nil
	}
	// Finish SIP delivery first. APNs cannot acknowledge or consume an SMS.
	err := d.sendAlerts(yakpush.ContextWithSMSRevision(ctx, revision), alerts, routes)
	if err != nil {
		if errors.Is(err, sipbridge.ErrSMSNotReady) {
			return nil
		}
		d.alertFailures++
		d.nextAlert = time.Now().Add(smsNotificationRetryDelay(d.alertFailures))
		return err
	}
	d.alertFailures = 0
	return nil
}

// Keep generic reminders coalesced. A preview represents exactly one message,
// so checkpoint each accepted preview before posting the next one.
func (d *yakSMSDispatcher) sendAlerts(ctx context.Context, refs []store.YakSMSRef, routes map[string]sipbridge.SMSRoute) error {
	finish := func(ref store.YakSMSRef) error {
		if ref.RetryAfterNS < 0 {
			return d.s.store.RemoveYakSMS(ctx, ref.ID)
		}
		return d.s.store.MarkYakSMSAlerted(ctx, ref.ID)
	}
	var generic []store.YakSMSRef
	var firstErr error
	// A single rejected preview must not suppress a different account's
	// alert. Give SIP another turn between slow batches.
	deadline := time.Now().Add(3 * time.Second)
	for _, ref := range refs {
		if ref.AlertTargets == "" && d.s.yakPushSettings.Multi() {
			// Legacy queue records were accepted before receiver enrollment.
			// Never disclose their contents to a newly imported device.
			if err := finish(ref); err != nil {
				return err
			}
			continue
		}
		if ref.AlertTargets == "" && !d.policy.AllowsPreview(ref.ID) {
			generic = append(generic, ref)
			continue
		}
		if time.Now().After(deadline) {
			break
		}
		var err error
		if ref.AlertTargets != "" {
			err = d.sendTargets(ctx, ref, routes[ref.DeviceID])
		} else {
			err = d.preview(ctx, ref, routes[ref.DeviceID])
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, sipbridge.ErrSMSNotReady) {
				return err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := finish(ref); err != nil {
			return err
		}
	}
	if len(generic) > 0 {
		if err := d.router.AlertSMS(ctx); err != nil {
			return err
		}
		for _, ref := range generic {
			if err := finish(ref); err != nil {
				return err
			}
		}
	}
	return firstErr
}

// Do not allow another preview to start after a successful opt-out. A
// concurrent settings update wakes the dispatcher to reconsider unsent rows.
func (d *yakSMSDispatcher) preview(ctx context.Context, ref store.YakSMSRef, route sipbridge.SMSRoute) error {
	d.s.yakSMSPolicyMu.Lock()
	defer d.s.yakSMSPolicyMu.Unlock()
	if len(d.s.yakSMSReplayWake) > 0 {
		return sipbridge.ErrSMSNotReady
	}
	title, body, err := d.alertText(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return d.router.PreviewSMS(ctx, route, title, body)
}

func (d *yakSMSDispatcher) alertText(ctx context.Context, ref store.YakSMSRef) (string, string, error) {
	msg, err := d.sourceSMS(ctx, ref)
	if err != nil {
		return "", "", err
	}
	device, err := d.s.store.Device(ctx, ref.DeviceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", "", err
	}
	// Do not fall back to hardware identifiers.
	label := firstNonEmpty(yakTitlePart(device.Name), "分机 "+ref.Extension)
	sender := firstNonEmpty(yakTitlePart(msg.Peer), "未知发件人")
	return label + " · " + sender, smsdecode.Preview(msg.Body), nil
}

var errYakMessageRejected = errors.New("Yak rejected SIP message")

type yakTargetRouter interface {
	TargetSMS(context.Context, sipbridge.SMSRoute, yakpush.AlertTarget, string, string) error
}

// Snapshot recipients at intake. Recheck opt-outs and the account again at
// delivery, and checkpoint each success even if another receiver is down.
func (d *yakSMSDispatcher) sendTargets(ctx context.Context, ref store.YakSMSRef, route sipbridge.SMSRoute) error {
	router, ok := d.router.(yakTargetRouter)
	if !ok || !d.s.yakPushSettings.Multi() {
		return sipbridge.ErrSMSNotReady
	}
	var pending []yakpush.AlertTarget
	if err := json.Unmarshal([]byte(ref.AlertTargets), &pending); err != nil {
		return err
	}
	var firstErr error
	for i := 0; i < len(pending); {
		target := pending[i]
		err := d.sendTarget(ctx, ref, route, target, router)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, sipbridge.ErrSMSNotReady) {
				return err
			}
			if firstErr == nil {
				firstErr = err
			}
			i++
			continue
		}
		pending = append(pending[:i], pending[i+1:]...)
		raw, err := json.Marshal(pending)
		if err != nil {
			return err
		}
		if err := d.s.store.UpdateYakTargets(ctx, ref.ID, string(raw)); err != nil {
			return err
		}
	}
	return firstErr
}

func (d *yakSMSDispatcher) sendTarget(ctx context.Context, ref store.YakSMSRef, route sipbridge.SMSRoute, target yakpush.AlertTarget, router yakTargetRouter) error {
	d.s.yakSMSPolicyMu.Lock()
	defer d.s.yakSMSPolicyMu.Unlock()
	if len(d.s.yakSMSReplayWake) > 0 {
		return sipbridge.ErrSMSNotReady
	}
	title, body, err := d.alertText(ctx, ref)
	if err != nil {
		return err
	}
	if !d.policy.AllowsPreview(ref.ID) || !target.Preview {
		title, body = "", ""
	}
	return router.TargetSMS(ctx, route, target, title, body)
}

func yakTitlePart(value string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, value)
	part := []rune(strings.Join(strings.Fields(clean), " "))
	if len(part) > 30 {
		return string(part[:29]) + "…"
	}
	return string(part)
}

func yakSMSReady(msg store.SMSMessage) bool {
	if !smsMessageReadyToNotify(msg) {
		return false
	}
	_, voicemail := smsdecode.ParseVoicemail(msg.Body)
	return !voicemail
}

func (d *yakSMSDispatcher) sourceSMS(ctx context.Context, ref store.YakSMSRef) (store.SMSMessage, error) {
	msg, err := d.s.store.SMSMessage(ctx, ref.ID)
	if err != nil {
		return store.SMSMessage{}, err
	}
	if msg.DeviceID != ref.DeviceID || (msg.Direction != "inbound" && msg.Direction != "received") || !yakSMSReady(msg) {
		return store.SMSMessage{}, store.ErrNotFound
	}
	return msg, nil
}

func (d *yakSMSDispatcher) deliver(ctx context.Context, ref store.YakSMSRef, route sipbridge.SMSRoute) error {
	msg, err := d.sourceSMS(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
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
		if !retry {
			var markErr error
			if d.policy.RetryUnconfirmed {
				markErr = db.MarkYakSMSUnconfirmed(ctx, ref.ID, started)
			} else if !ref.Alerted {
				markErr = db.MarkYakSMSAlertOnly(ctx, ref.ID)
			}
			if markErr != nil {
				// A persistence failure is not permission to repeat a write.
				d.removeID = ref.ID
				return markErr
			}
		}
		return err
	}
	// A permanent rejection must not suppress the subscribed system alert.
	// Do not try the same chat write again on a different registered flow.
	return errYakMessageRejected
}
