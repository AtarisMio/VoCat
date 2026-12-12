package sipbridge

import (
	"context"

	"vocat/internal/sipbridge/endpoint"
)

// TestMessage without a target tests only the generic alert path.
func (b *Bridge) TestMessage(ctx context.Context) error {
	if b == nil || b.pushSettings == nil {
		return ErrSMSNotReady
	}
	return b.AlertSMS(ctx)
}

// TestExtensionMessage exercises the real SIP route without sending a carrier
// SMS or allowing arbitrary content or destinations from an HTTP request.
func (b *Bridge) TestExtensionMessage(ctx context.Context, extension string) error {
	if b == nil || b.pushSettings == nil || !validExtension(extension) {
		return endpoint.ErrMessageOffline
	}
	b.mu.Lock()
	account, ok := b.routeLocked(extension)
	b.mu.Unlock()
	if !ok {
		return endpoint.ErrMessageOffline
	}
	route := b.SMSRoute(account.DeviceID, b.pushSettings.SMSRevision())
	if route.Extension != extension {
		return endpoint.ErrMessageOffline
	}
	return b.SendDeviceSMS(ctx, route, "vocat-test", "这是一条由 VoCat 发送的 YakPhone 测试消息。")
}

// TestPreview exercises only the display path. There is no SMS or SIP write.
func (b *Bridge) TestPreview(ctx context.Context) error {
	if b == nil || b.pushSettings == nil || !b.push.SupportsMessage() {
		return ErrSMSNotReady
	}
	return b.withSMS(ctx, func() error {
		return b.push.NotifyPreview(ctx, "VoCat · 短信预览测试", "这是一条测试短信，仅用于检查锁屏预览。")
	})
}
