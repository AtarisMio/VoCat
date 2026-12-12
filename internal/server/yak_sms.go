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
}

func newYakSMSDispatcher(s *Server, router yakSMSRouter) *yakSMSDispatcher {
	return &yakSMSDispatcher{s: s, router: router, cursor: s.store.StartupSMSMessageID()}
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
			if !waitSMSInserted(ctx, smsNotificationPollInterval, inserted) {
				return
			}
		}
	}()
}

func (d *yakSMSDispatcher) tick(ctx context.Context) error {
	db := d.s.store
	if !d.initialized {
		if err := db.EnsureYakSMSQueue(ctx); err != nil {
			return err
		}
	}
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
				if err := db.QueueYakSMS(ctx, ref); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
		}
		d.cursor = msg.ID
	}
	refs, err := db.PendingYakSMS(ctx)
	if err != nil || !ready {
		return err
	}
	return d.flush(ctx, refs)
}

func (d *yakSMSDispatcher) flush(ctx context.Context, refs []store.YakSMSRef) error {
	db := d.s.store
	revision := d.revision
	// Limit a large backlog and pause only the affected extension. A
	// sleeping handset may still have a registration until the TLS flow dies.
	attempts := make(map[string]int)
	for ext, until := range d.paused {
		if !time.Now().Before(until) {
			delete(d.paused, ext)
		}
	}
	var alertIDs []int64
	for _, ref := range refs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		route := d.router.SMSRoute(ref.DeviceID, revision)
		if route.Extension == ref.Extension && route.Revision == ref.Revision {
			if attempts[ref.Extension] >= 8 {
				continue
			}
			deliveryErr := endpoint.ErrMessageOffline
			_, paused := d.paused[ref.Extension]
			if route.Registered && !paused {
				attempts[ref.Extension]++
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
				// Don't replay the body. The generic alert can't create a
				// second conversation even if only the response was lost.
				d.paused[ref.Extension] = time.Now().Add(30 * time.Second)
				if !ref.Alerted {
					alertIDs = append(alertIDs, ref.ID)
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
	// Keep the existing decoder's representation of binary SMS and voicemail
	// controls. Do not trim, annotate or otherwise rewrite ordinary text.
	err = d.router.SendDeviceSMS(ctx, route, firstNonEmpty(msg.Peer, "anonymous"), smsdecode.Preview(msg.Body))
	var deferred *endpoint.MessageDeferred
	if err == nil || errors.As(err, &deferred) || errors.Is(err, endpoint.ErrMessageOffline) || errors.Is(err, sipbridge.ErrSMSNotReady) {
		return err
	}
	// A failed write may have reached the handset. Never repeat it through
	// another registration or a device-wide APNs chat message.
	if d.s.logger != nil {
		d.s.logger.Warn("Yak SIP message not confirmed", "category", "sms", "sms_id", ref.ID, "unconfirmed", errors.Is(err, endpoint.ErrMessageUnconfirmed))
	}
	if errors.Is(err, endpoint.ErrMessageUnconfirmed) {
		return err
	}
	return nil
}
