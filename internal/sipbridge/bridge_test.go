package sipbridge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"vocat/internal/vowifi"
)

func TestConfigurationIsOptInAndLocal(t *testing.T) {
	config := map[string]string{}
	get := func(key string) string { return config[key] }
	if options, err := FromEnvironment(get); options != nil || err != nil {
		t.Fatalf("absent listen address must leave SIP disabled: %v, %v", options, err)
	}
	config["VOCAT_SIP_LISTEN"] = "0.0.0.0:5060"
	if _, err := FromEnvironment(get); err == nil {
		t.Fatal("wildcard listener accepted")
	}
	config["VOCAT_SIP_LISTEN"] = "192.168.50.1:5060"
	config["VOCAT_SIP_LAN"] = "192.168.50.0/24"
	config["VOCAT_SIP_EXTENSION"] = "6001"
	config["VOCAT_SIP_DEVICE"] = "ec20"
	config["VOCAT_SIP_PASSWORD"] = "example-test-extension-secret"
	if options, err := FromEnvironment(get); err != nil || options == nil || options.DeviceID != "ec20" {
		t.Fatalf("valid LAN configuration failed: %v, %v", options, err)
	}
}

func TestSIPAcceptsVerifierAndOptionalPush(t *testing.T) {
	config := map[string]string{
		"VOCAT_SIP_LISTEN": "192.168.50.1:5060", "VOCAT_SIP_LAN": "192.168.50.0/24",
		"VOCAT_SIP_EXTENSION": "6001", "VOCAT_SIP_DEVICE": "ec20",
		"VOCAT_SIP_HA1": "a1d0c6e83f027327d8461063f4ac58a6",
	}
	get := func(key string) string { return config[key] }
	options, err := FromEnvironment(get)
	if err != nil || options == nil || options.Endpoint.Password != "" || options.YakPush != nil {
		t.Fatal("valid verifier should enable SIP without configuring push")
	}
	config["VOCAT_YAK_PUSH_TOKEN"] = "valid-opaque-test-token"
	if options, err := FromEnvironment(get); err != nil || options.YakPush == nil {
		t.Fatal("configured token should enable push")
	}
	config["VOCAT_SIP_PASSWORD"] = "another-extension-test-password"
	if _, err := FromEnvironment(get); err == nil {
		t.Fatal("providing both verifier and password should be rejected")
	}
}

func TestMediaLeaseRejectsOverlappingConsumers(t *testing.T) {
	bridge := &Bridge{}
	release, ok := bridge.ClaimMedia("ec20", "incoming-1")
	if !ok {
		t.Fatal("first claim failed")
	}
	if _, ok := bridge.ClaimMedia("ec20", "incoming-1"); ok {
		t.Fatal("two consumers can read the same call audio")
	}
	release()
	later, ok := bridge.ClaimMedia("ec20", "incoming-1")
	if !ok {
		t.Fatal("lease was not released")
	}
	defer later()
	release()
	if _, ok := bridge.ClaimMedia("ec20", "incoming-1"); ok {
		t.Fatal("prior release invalidated the new claim")
	}
}

func TestCallerCancelsBeforeHandsetAnswers(t *testing.T) {
	carrier := &testIMS{state: "ringing"}
	phoneRinging := make(chan struct{})
	ringCanceled := make(chan struct{})
	bridge := &Bridge{
		deviceID: "ec20", ims: carrier, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		dial: func(ctx context.Context, _ string, _ string) (phoneLeg, error) {
			close(phoneRinging)
			<-ctx.Done()
			close(ringCanceled)
			return nil, ctx.Err()
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		bridge.deliver(ctx, bridge.deviceID, "1001", "incoming-1", "+4300")
	}()
	waitForTest(t, ctx, phoneRinging)
	carrier.setState("ended")
	waitForTest(t, ctx, ringCanceled)
	waitForTest(t, ctx, finished)
	if carrier.answered != 0 || carrier.hungUp != 0 {
		t.Fatalf("bridge touched an ended call: answer=%d, hangup=%d", carrier.answered, carrier.hungUp)
	}
}

func TestFailedPhoneDialDoesNotAnswerCarrier(t *testing.T) {
	carrier := &testIMS{state: "ringing"}
	bridge := &Bridge{
		deviceID: "ec20", ims: carrier, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		dial: func(context.Context, string, string) (phoneLeg, error) {
			return nil, errors.New("unreachable")
		},
	}
	bridge.deliver(context.Background(), bridge.deviceID, "1001", "incoming-1", "+4300")
	if carrier.answered != 0 || carrier.hungUp != 0 {
		t.Fatal("unreachable Yak extension must leave the original ring alone")
	}
}

func waitForTest(t *testing.T, ctx context.Context, result <-chan struct{}) {
	t.Helper()
	select {
	case <-result:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type testIMS struct {
	mu       sync.Mutex
	state    string
	media    *testPCM
	answered int
	hungUp   int
}

func (f *testIMS) setState(state string) {
	f.mu.Lock()
	f.state = state
	f.mu.Unlock()
}

func (f *testIMS) Calls(string) ([]vowifi.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []vowifi.Call{{ID: "incoming-1", Direction: "incoming", State: f.state}}, nil
}

func (f *testIMS) AnswerCall(context.Context, string, string) (vowifi.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answered++
	f.state = "active"
	return vowifi.Call{}, nil
}

func (f *testIMS) HangupCall(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hungUp++
	f.state = "ended"
	return nil
}

func (f *testIMS) CallMedia(context.Context, string, string) (vowifi.CallMedia, error) {
	if f.media != nil {
		return f.media, nil
	}
	return nil, errors.New("not ready")
}

func TestAnswerBridgesAudioBothWaysAndHangup(t *testing.T) {
	carrierPCM := newTestPCM()
	phone := &testPhone{testPCM: newTestPCM(), done: make(chan struct{})}
	carrier := &testIMS{state: "ringing", media: carrierPCM}
	bridge := &Bridge{
		deviceID: "ec20", ims: carrier, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		dial: func(context.Context, string, string) (phoneLeg, error) {
			return phone, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		bridge.deliver(ctx, bridge.deviceID, "1001", "incoming-1", "+4300")
	}()

	carrierPCM.incoming <- []int16{7654}
	phone.incoming <- []int16{-1234}
	for _, test := range []struct {
		target <-chan []int16
		want   int16
	}{{phone.written, 7654}, {carrierPCM.written, -1234}} {
		select {
		case samples := <-test.target:
			if len(samples) != 1 || samples[0] != test.want {
				t.Fatalf("audio changed: %v, want %d", samples, test.want)
			}
		case <-ctx.Done():
			t.Fatal("audio was not forwarded")
		}
	}
	close(phone.done)
	waitForTest(t, ctx, finished)
	if carrier.answered != 1 || carrier.hungUp != 1 {
		t.Fatalf("answer=%d, hangup=%d; expected one of each", carrier.answered, carrier.hungUp)
	}
}

func TestCellularIncomingAnswersAfterYakAndReleasesTheCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	carrier := &testCellularCall{testIMS: &testIMS{state: "ringing", media: newTestPCM()}, closed: make(chan struct{})}
	yak := &testPhone{testPCM: newTestPCM(), done: make(chan struct{})}
	ringing, answer := make(chan struct{}), make(chan struct{})
	bridge := &Bridge{
		ctx: ctx, deviceID: "ec20", logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		dial: func(ctx context.Context, _ string, caller string) (phoneLeg, error) {
			if caller != "+12025550123" {
				return nil, errors.New("unexpected caller")
			}
			close(ringing)
			select {
			case <-answer:
				return yak, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	bridge.IncomingCellular("ec20", "1", "+12025550123", carrier)
	waitForTest(t, ctx, ringing)
	if phase, _ := carrier.State(ctx); phase != "ringing" {
		t.Fatalf("EC20 was answered before Yak picked up: %s", phase)
	}
	close(answer)
	carrier.media.incoming <- []int16{1000}
	yak.incoming <- []int16{-1000}
	for _, sample := range []struct {
		sink <-chan []int16
		want int16
	}{{yak.written, 1000}, {carrier.media.written, -1000}} {
		select {
		case value := <-sample.sink:
			if !slices.Equal(value, []int16{sample.want}) {
				t.Fatalf("unexpected PCM: %v", value)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(yak.done)
	waitForTest(t, ctx, carrier.closed)
	if carrier.answered != 1 || carrier.hungUp != 1 {
		t.Fatalf("cellular answer=%d, hangup=%d", carrier.answered, carrier.hungUp)
	}
}

type testCellularCall struct {
	*testIMS
	closed chan struct{}
}

func (f *testCellularCall) State(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *testCellularCall) Answer(ctx context.Context) error {
	_, err := f.AnswerCall(ctx, "", "")
	return err
}

func (f *testCellularCall) Hangup(ctx context.Context) error { return f.HangupCall(ctx, "", "") }

func (f *testCellularCall) CallMedia(ctx context.Context) (vowifi.CallMedia, error) {
	return f.testIMS.CallMedia(ctx, "", "")
}

func (f *testCellularCall) Close() error { close(f.closed); return nil }

type testPCM struct {
	incoming chan []int16
	written  chan []int16
}

func newTestPCM() *testPCM {
	return &testPCM{incoming: make(chan []int16, 1), written: make(chan []int16, 1)}
}

func (p *testPCM) Codec() string { return "PCMA" }

func (p *testPCM) ReadPCM(ctx context.Context) ([]int16, error) {
	select {
	case samples := <-p.incoming:
		return samples, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *testPCM) WritePCM(samples []int16) error {
	p.written <- samples
	return nil
}

type testPhone struct {
	*testPCM
	done chan struct{}
}

func (p *testPhone) Done() <-chan struct{} { return p.done }
func (p *testPhone) Close() error          { return nil }
