package sipbridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"vocat/internal/sipbridge/endpoint"
)

const testRingTimeout = 25 * time.Second

var (
	ErrTestCallBusy        = errors.New("another call has priority over the test call")
	ErrTestCallUnavailable = errors.New("the SIP extension is unavailable for a test call")
	errTestCallEnded       = errors.New("the handset ended the test before the tone finished")
)

type activeTestCall struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// TestCall rings the configured SIP extension and plays an audio test tone
// after the handset answers. It uses no carrier call or modem audio.
func (b *Bridge) TestCall(ctx context.Context) error { return b.TestExtension(ctx, "") }

func (b *Bridge) TestExtension(ctx context.Context, extension string) (err error) {
	if b == nil || b.dial == nil || b.ctx == nil || b.ctx.Err() != nil {
		return ErrTestCallUnavailable
	}
	if b.pushSettings != nil && !b.pushSettings.AllowsCalls() {
		return ErrTestCallUnavailable
	}
	callCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopOnClose := context.AfterFunc(b.ctx, func() { cancel(context.Canceled) })
	defer stopOnClose()
	if err := callCtx.Err(); err != nil {
		return err
	}
	test := &activeTestCall{cancel: cancel, done: make(chan struct{})}
	b.mu.Lock()
	if b.listener != nil && extension == "" {
		extension = b.listener.current.Extension
	}
	_, known := b.routeLocked(extension)
	if b.listener != nil && (!known || !b.listener.running()) {
		b.mu.Unlock()
		return ErrTestCallUnavailable
	}
	if b.busy || b.test != nil {
		b.mu.Unlock()
		return ErrTestCallBusy
	}
	b.test = test
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.test = nil
		close(test.done)
		b.mu.Unlock()
	}()

	ringCtx, stopRinging := context.WithTimeout(callCtx, testRingTimeout)
	phone, err := b.dial(ringCtx, extension, endpoint.TestCaller)
	stopRinging()
	if err != nil {
		if cause := context.Cause(callCtx); cause != nil {
			return cause
		}
		return err
	}
	defer func() {
		if closeErr := phone.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	return playTestTone(callCtx, phone)
}

func playTestTone(ctx context.Context, phone phoneLeg) error {
	const frameDuration = 20 * time.Millisecond
	const sampleRate = 8000
	const frameSamples = sampleRate / int(time.Second/frameDuration)
	const totalSamples = 2 * sampleRate
	const fadeSamples = sampleRate / 25
	const amplitude = 2400
	const angle = 2 * math.Pi * 440 / sampleRate

	// A public session drops outbound audio until it authenticates the
	// handset's translated source port. Start the two-second tone only then.
	if media, ok := phone.(interface{ PublicMediaReady() <-chan struct{} }); ok {
		if ready := media.PublicMediaReady(); ready != nil {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-phone.Done():
				return errTestCallEnded
			case <-time.After(5 * time.Second):
				return fmt.Errorf("waiting for authenticated handset SRTP: %w", context.DeadlineExceeded)
			case <-ready:
			}
		}
	}
	ticker := time.NewTicker(frameDuration)
	defer ticker.Stop()
	var pcm [frameSamples]int16
	for offset := 0; offset < totalSamples; offset += frameSamples {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-phone.Done():
			return errTestCallEnded
		case <-ticker.C:
		}
		for i := range pcm {
			position := offset + i
			distance := min(position, totalSamples-1-position, fadeSamples)
			envelope := float64(distance) / fadeSamples
			pcm[i] = int16(amplitude * envelope * math.Sin(angle*float64(position)))
		}
		if err := phone.WritePCM(pcm[:]); err != nil {
			return err
		}
	}
	return nil
}
