package sipbridge

import (
	"context"
	"errors"
)

// TestMessage sends a fixed synthetic notification to the configured device.
func (b *Bridge) TestMessage(ctx context.Context) error {
	if b == nil || b.pushSettings == nil || !b.push.SupportsMessage() {
		return errors.New("YakPhone message testing is unavailable")
	}
	attempted := false
	err := b.pushSettings.WithSMS(ctx, func() error {
		attempted = true
		return b.push.NotifyMessage(ctx, pushURI("vocat-test", b.pushHost), "这是一条由 VoCat 发送的 YakPhone 测试消息。")
	})
	if !attempted {
		return errors.New("YakPhone message push is not ready")
	}
	return err
}
