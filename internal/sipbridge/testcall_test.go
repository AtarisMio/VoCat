package sipbridge

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/sipbridge/endpoint"
)

func TestLocalSIPTestCallPlaysToneAndHangsUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	phone := &toneTestPhone{done: make(chan struct{})}
	bridge := &Bridge{
		ctx: ctx,
		dial: func(ctx context.Context, _ string, caller string) (phoneLeg, error) {
			if caller != endpoint.TestCaller {
				t.Fatalf("unexpected SIP caller for local test: %q", caller)
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > testRingTimeout {
				t.Fatal("test ringing did not bound the dial")
			}
			return phone, nil
		},
	}
	if err := bridge.TestCall(ctx); err != nil {
		t.Fatal(err)
	}
	if !phone.closed || phone.frames != 100 || phone.badFrame || !phone.hasAudio {
		t.Fatalf("closed=%t frames=%d invalid frame=%t audible=%t", phone.closed, phone.frames, phone.badFrame, phone.hasAudio)
	}
	if bridge.test != nil {
		t.Fatal("test call did not release the SIP extension")
	}
}

func TestRealCallCancelsTestAndRetainsPriority(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	dialing, released := make(chan struct{}), make(chan struct{})
	bridge := &Bridge{
		ctx: ctx,
		dial: func(ctx context.Context, _ string, _ string) (phoneLeg, error) {
			close(dialing)
			<-ctx.Done()
			close(released)
			return nil, ctx.Err()
		},
	}
	result := make(chan error, 1)
	go func() { result <- bridge.TestCall(ctx) }()
	waitForTest(t, ctx, dialing)
	if err := bridge.TestCall(ctx); !errors.Is(err, ErrTestCallBusy) {
		t.Fatalf("parallel test call returned %v", err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	defer close(finish)
	if !bridge.queue(bridge.DeviceID(), func(string) {
		close(started)
		<-finish
	}) {
		t.Fatal("real call was refused while a test call was running")
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrTestCallBusy) {
			t.Fatalf("test call cancellation returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("real call did not interrupt the test")
	}
	waitForTest(t, ctx, started)
	if !channelClosed(released) {
		t.Fatal("real call started before the test released the extension")
	}
	if err := bridge.TestCall(ctx); !errors.Is(err, ErrTestCallBusy) {
		t.Fatalf("test attempted to interrupt a real call: %v", err)
	}
}

func TestSIPTestCallHonorsHandsetHangup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	phone := &toneTestPhone{done: make(chan struct{})}
	close(phone.done)
	bridge := &Bridge{ctx: ctx, dial: func(context.Context, string, string) (phoneLeg, error) { return phone, nil }}
	if err := bridge.TestCall(ctx); !errors.Is(err, errTestCallEnded) || !phone.closed || phone.frames != 0 {
		t.Fatalf("handset hangup returned %v, closed=%t frames=%d", err, phone.closed, phone.frames)
	}
}

type toneTestPhone struct {
	done     chan struct{}
	closed   bool
	frames   int
	badFrame bool
	hasAudio bool
}

func (p *toneTestPhone) Done() <-chan struct{} { return p.done }

func (p *toneTestPhone) Close() error {
	p.closed = true
	return nil
}

func (p *toneTestPhone) ReadPCM(context.Context) ([]int16, error) {
	return nil, errors.New("the local audio test does not read handset audio")
}

func (p *toneTestPhone) WritePCM(samples []int16) error {
	p.frames++
	if len(samples) != 160 {
		p.badFrame = true
	}
	for _, sample := range samples {
		p.hasAudio = p.hasAudio || sample != 0
		p.badFrame = p.badFrame || sample < -2400 || sample > 2400
	}
	return nil
}

type publicToneTestPhone struct {
	toneTestPhone
	ready chan struct{}
}

func (p *publicToneTestPhone) PublicMediaReady() <-chan struct{} { return p.ready }

func TestPublicTestToneWaitsForAuthenticatedMedia(t *testing.T) {
	for _, tc := range []struct {
		name     string
		want     error
		duration time.Duration
		frames   int
	}{
		{"delayed media", nil, 5 * time.Second, 100},
		{"no media", context.DeadlineExceeded, 5 * time.Second, 0},
		{"cancel", ErrTestCallBusy, 3 * time.Second, 0},
		{"hangup", errTestCallEnded, 3 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				phone := &publicToneTestPhone{toneTestPhone: toneTestPhone{done: make(chan struct{})}, ready: make(chan struct{})}
				bridge := &Bridge{ctx: t.Context(), dial: func(context.Context, string, string) (phoneLeg, error) { return phone, nil }}
				// Delay media longer than the entire two-second tone.
				time.AfterFunc(3*time.Second, func() {
					switch tc.want {
					case nil:
						close(phone.ready)
					case ErrTestCallBusy:
						cancel(ErrTestCallBusy)
					case errTestCallEnded:
						close(phone.done)
					}
				})
				start := time.Now()
				err := bridge.TestCall(ctx)
				if !errors.Is(err, tc.want) || !phone.closed {
					t.Fatalf("test call returned %v, expected %v, closed=%t", err, tc.want, phone.closed)
				}
				if elapsed := time.Since(start); elapsed != tc.duration || phone.frames != tc.frames {
					t.Fatalf("duration=%v frames=%d, want %v and %d", elapsed, phone.frames, tc.duration, tc.frames)
				}
			})
		})
	}
}
