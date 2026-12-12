package sipbridge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/yakpush"
)

// SMSRoute pins one device to one account. Persist only its public identifiers
// and opaque revision. The actual registration must be looked up on each try.
type SMSRoute struct {
	DeviceID, Extension, Revision string
	Registered                    bool
	RegisteredAt                  time.Time
	pushRevision                  string
	service                       *endpoint.Endpoint
	binding                       endpoint.Binding
}

var ErrSMSNotReady = errors.New("Yak SMS delivery is not enabled or not ready")

func (b *Bridge) SMSRoute(deviceID, pushRevision string) SMSRoute {
	b.mu.Lock()
	defer b.mu.Unlock()
	ext := b.extensionLocked(deviceID)
	account, ok := b.routeLocked(ext)
	if !ok || account.DeviceID != deviceID || b.listener.current.Transport != "tls" {
		return SMSRoute{}
	}
	// A password rotation or replacement phone must not inherit the backlog.
	// Do not store a SIP verifier or any push credentials in the queue.
	mac := hmac.New(sha256.New, []byte(account.Verifier))
	mac.Write([]byte("vocat-yak-sms-v1\x00" + pushRevision + "\x00" + deviceID + "\x00" + ext))
	route := SMSRoute{DeviceID: deviceID, Extension: ext, Revision: hex.EncodeToString(mac.Sum(nil)), pushRevision: pushRevision}
	if b.listener.running() && b.listener.service.Secure() {
		route.service = b.listener.service
		route.binding, route.Registered = route.service.LookupExtension(ext)
		route.RegisteredAt = route.binding.RegisteredAt()
	}
	return route
}

func (b *Bridge) withSMS(ctx context.Context, send func() error) error {
	if b.pushSettings == nil {
		return send()
	}
	result := ErrSMSNotReady
	err := b.pushSettings.WithSMS(ctx, func() error {
		result = send()
		return result
	})
	if err != nil {
		return err
	}
	return result
}

func (b *Bridge) SendDeviceSMS(ctx context.Context, route SMSRoute, sender, body string) error {
	if !route.Registered || route.service == nil {
		return endpoint.ErrMessageOffline
	}
	ctx = yakpush.ContextWithSMSRevision(ctx, route.pushRevision)
	return b.withSMS(ctx, func() error {
		// Listener replacement closes all previous TLS flows. Never pick a
		// substitute registration if the snapshot has gone stale.
		return route.service.SendMessage(ctx, route.binding, sipSender(sender), body)
	})
}

// AlertSMS can only ask for a generic lock-screen notification. In particular
// the device-wide APNs token is never used for a chat message.
func (b *Bridge) AlertSMS(ctx context.Context) error {
	if b == nil || !b.push.SupportsMessage() {
		return ErrSMSNotReady
	}
	return b.withSMS(ctx, func() error { return b.push.NotifyAlert(ctx) })
}

// PreviewSMS posts a display-only alert, never a Yak chat message. Check the
// account again after acquiring the push settings guard, before handing any
// content to the relay. A replacement phone must not receive a queued preview.
func (b *Bridge) PreviewSMS(ctx context.Context, route SMSRoute, title, body string) error {
	if b == nil || !b.push.SupportsMessage() || route.Extension == "" || route.Revision == "" {
		return ErrSMSNotReady
	}
	ctx = yakpush.ContextWithSMSRevision(ctx, route.pushRevision)
	return b.withSMS(ctx, func() error {
		current := b.SMSRoute(route.DeviceID, route.pushRevision)
		if current.Extension != route.Extension || current.Revision != route.Revision {
			return ErrSMSNotReady
		}
		return b.push.NotifyPreview(ctx, title, body)
	})
}

// TargetSMS sends an APNs notification to one previously selected receiver.
// Only the SIP route writes a chat. Stale routes never fall back to v1.
func (b *Bridge) TargetSMS(ctx context.Context, route SMSRoute, target yakpush.AlertTarget, title, body string) error {
	if b == nil || !b.push.SupportsMessage() || !b.pushSettings.Multi() || route.Extension == "" || route.Revision == "" {
		return ErrSMSNotReady
	}
	ctx = yakpush.ContextWithSMSRevision(ctx, route.pushRevision)
	return b.withSMS(ctx, func() error {
		current := b.SMSRoute(route.DeviceID, route.pushRevision)
		if current.Extension != route.Extension || current.Revision != route.Revision {
			return ErrSMSNotReady
		}
		return b.pushSettings.NotifyTarget(ctx, b.push, target, route.Extension, title, body)
	})
}
