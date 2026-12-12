package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

const (
	outDialing  = `+CLCC: 3,0,2,0,0,"10086",129`
	outAlerting = `+CLCC: 3,0,3,0,0,"10086",129`
	outActive   = `+CLCC: 3,0,0,0,0,"10086",129`
)

type sipDialFixture struct {
	fakeDeviceController
	t        *testing.T
	commands []string
	run      func(string) (modem.Response, error)
	locked   bool
}

func (f *sipDialFixture) ExecuteAT(_ context.Context, id, command string) (modem.Response, error) {
	if id != f.entry.ID {
		f.t.Fatal("wrong modem selected")
	}
	if (strings.HasPrefix(command, "ATD") || command == "ATH") && !f.locked {
		f.t.Fatal("voice action outside modem lock")
	}
	f.commands = append(f.commands, command)
	return f.run(command)
}
func (f *sipDialFixture) WithCellularCallAT(ctx context.Context, id string, run func(cellularCallAT) error) error {
	if f.locked {
		f.t.Fatal("recursive modem lock")
	}
	f.locked = true
	defer func() { f.locked = false }()
	return run(func(ctx context.Context, command string) (modem.Response, error) {
		return f.ExecuteAT(ctx, id, command)
	})
}

func outboundFixture(t *testing.T, snapshots ...[]string) (*Server, *sipDialFixture, store.Device, *cellularSIPAudioFixture) {
	t.Helper()
	cfg := store.Device{ID: "ec20-1", Name: "phone", DeviceType: store.DeviceTypePCIeEC20EC25, ModemIMEI: "000000000000001"}
	f := &sipDialFixture{t: t}
	f.entry = device.Device{ID: "physical-1", Discovered: true, Candidate: modem.Candidate{USBPath: "1-3.1", USBGeneration: "1:42", ATPort: modem.Port{Path: "/dev/ttyUSB2"}}, Snapshot: &device.Snapshot{IMEI: cfg.ModemIMEI, ICCID: "test-sim", Responsive: true, SIMReady: true, RegistrationStatus: 1}}
	f.run = func(cmd string) (modem.Response, error) {
		r := modem.Response{Final: "OK"}
		switch cmd {
		case "AT+CLCC":
			if len(snapshots) == 0 {
				t.Fatalf("unexpected CLCC after %v", f.commands)
			}
			r.Lines, snapshots = snapshots[0], snapshots[1:]
		case "AT+QPCMV?":
			r.Lines = []string{"+QPCMV: 1,2"}
		case "ATD10086;", "ATH":
		default:
			t.Fatalf("unexpected modem command %q", cmd)
		}
		return r, nil
	}
	audio := &cellularSIPAudioFixture{session: &cellularSIPPCMFixture{}}
	return &Server{devices: f}, f, cfg, audio
}

func TestSIPOutboundNumber(t *testing.T) {
	for _, n := range []string{"10086", "10000", "13800138000", "+12025550171", "+8613800138000", "01087654321"} {
		if !validSIPDialNumber(n) {
			t.Errorf("rejected normal number %q", n)
		}
	}
	for _, n := range []string{"", "110", "120", "119", "122", "911", "112", "+911", "+86110", "0086120", "00112", "1234567890123456", "+001238900", "10086;", "*1234#", "12345\rATH", "12 345", "123%40", "12+345", "++12345", "１２３４５"} {
		if validSIPDialNumber(n) {
			t.Errorf("accepted invalid number %q", n)
		}
	}
}

func TestSIPOutboundConnectsOnlyAfterActive(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, []string{sipNativeData}, nil, []string{outDialing, sipNativeData}, []string{outAlerting}, []string{outActive}, []string{outActive}, []string{outActive}, []string{outActive})
	call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	if call.DeviceID != cfg.ID || call.ID != "3" || !slices.Equal(f.commands, []string{"AT+CLCC", "AT+QPCMV?", "AT+CLCC", "ATD10086;", "AT+CLCC", "AT+CLCC", "AT+CLCC"}) {
		t.Fatalf("wrong call or premature answer: %v", f.commands)
	}
	if cellularMediaOwner.TryLock() {
		cellularMediaOwner.Unlock()
		t.Fatal("audio not reserved for SIP")
	}
	if state, err := call.State(t.Context()); err != nil || state != "active" {
		t.Fatalf("state %q %v", state, err)
	}
	if media, err := call.CallMedia(t.Context()); err != nil || media != audio.session {
		t.Fatalf("media %v %v", media, err)
	}
	if err := call.Hangup(t.Context()); err != nil || f.commands[len(f.commands)-1] != "ATH" {
		t.Fatalf("hangup: %v %v", f.commands, err)
	}
	if err := call.Close(); err != nil || !audio.session.closed {
		t.Fatalf("close: %v", err)
	}
	if !cellularMediaOwner.TryLock() {
		t.Fatal("did not release audio")
	}
	cellularMediaOwner.Unlock()
}

func TestSIPOutboundRefusesUnsafeTargets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*device.Device)
		busy   [][]string
	}{
		{"imei swapped", func(d *device.Device) { d.Snapshot.IMEI = "000000000000002" }, nil},
		{"offline", func(d *device.Device) { d.Discovered = false }, nil},
		{"no SIM", func(d *device.Device) { d.Snapshot.SIMReady = false }, nil},
		{"not registered", func(d *device.Device) { d.Snapshot.RegistrationStatus = 2 }, nil},
		{"flight mode", func(d *device.Device) { d.Snapshot.FlightMode = true }, nil},
		{"ringing", nil, [][]string{{sipNativeRinging}}},
		{"another call before dial", nil, [][]string{nil, {sipNativeActive}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, cfg, audio := outboundFixture(t, tc.busy...)
			if tc.change != nil {
				tc.change(&f.entry)
			}
			if call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio); err == nil || call != nil || slices.Contains(f.commands, "ATD10086;") {
				t.Fatalf("unsafe dial: %v %v", f.commands, err)
			}
			if !cellularMediaOwner.TryLock() {
				t.Fatal("failed call leaked the audio claim")
			}
			cellularMediaOwner.Unlock()
		})
	}
}

func TestSIPOutboundCancelPinsOnlyOriginalCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		live []string
		hang bool
	}{
		{"alerting", []string{outAlerting}, true},
		{"answered meanwhile", []string{outActive}, true},
		{"already ended", nil, false},
		{"incoming replacement", []string{sipNativeRinging}, false},
		{"different number", []string{strings.Replace(outActive, "10086", "10000", 1)}, false},
		{"different index", []string{strings.Replace(outActive, "3,0", "4,0", 1)}, false},
		{"multiple", []string{outActive, sipNativeRinging}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outDialing}, tc.live)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			base := f.run
			f.run = func(cmd string) (modem.Response, error) {
				r, err := base(cmd)
				if slices.Contains(r.Lines, outDialing) {
					cancel()
				}
				return r, err
			}
			call, err := s.dialCellularSIP(ctx, cfg, f.entry.ID, "10086", audio)
			if call != nil || !errors.Is(err, context.Canceled) || slices.Contains(f.commands, "ATH") != tc.hang {
				t.Fatalf("commands %v error %v", f.commands, err)
			}
		})
	}
}

func TestSIPOutboundCancelDuringATD(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outAlerting}, []string{outActive})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := f.run
	f.run = func(cmd string) (modem.Response, error) {
		if cmd == "ATD10086;" {
			cancel()
			return modem.Response{}, context.Canceled
		}
		return base(cmd)
	}
	if call, err := s.dialCellularSIP(ctx, cfg, f.entry.ID, "10086", audio); call != nil || err == nil || !slices.Contains(f.commands, "ATH") {
		t.Fatalf("orphaned ATD: %v %v", f.commands, err)
	}
}

func TestSIPOutboundSetupTimeout(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outDialing}, []string{outDialing})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if call, err := s.dialCellularSIP(ctx, cfg, f.entry.ID, "10086", audio); call != nil || !errors.Is(err, context.DeadlineExceeded) || !slices.Contains(f.commands, "ATH") {
		t.Fatalf("timed out dial: %v %v", f.commands, err)
	}
}

func TestSIPOutboundAlertingWithoutModemLock(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outAlerting}, []string{outAlerting}, []string{outActive})
	count := 0
	call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio, func() {
		count++
		if f.locked {
			t.Fatal("ringback under modem lock")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	if count != 1 {
		t.Fatalf("sent ringback %d times", count)
	}
}

func TestSIPOutboundRejectsLostIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*device.Device)
		live   []string
	}{
		{"sim swapped", func(d *device.Device) { d.Snapshot.ICCID = "other-sim" }, nil},
		{"usb generation changed", func(d *device.Device) { d.Candidate.USBGeneration = "1:43" }, nil},
		{"voice ended", nil, nil},
		{"direction changed", nil, []string{sipNativeActive}},
		{"number changed", nil, []string{strings.Replace(outActive, "10086", "10000", 1)}},
		{"multi-party started", nil, []string{strings.Replace(outActive, "0,0,0,0", "0,0,0,1", 1)}},
		{"state regressed", nil, []string{outDialing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outAlerting}, tc.live)
			call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio, func() {
				if tc.change != nil {
					tc.change(&f.entry)
				}
			})
			if err == nil || call != nil || slices.Contains(f.commands, "ATH") {
				t.Fatalf("accepted or ended replacement: %v %v", f.commands, err)
			}
		})
	}
}

func TestSIPOutboundRejectsAudioBusy(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t)
	if !cellularMediaOwner.TryLock() {
		t.Fatal("audio unavailable on test entry")
	}
	defer cellularMediaOwner.Unlock()
	if call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio); call != nil || err == nil || len(f.commands) != 0 {
		t.Fatalf("attempted dial with audio busy: %v %v", f.commands, err)
	}
}

func TestSIPOutboundRedactsModemErrors(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil)
	base := f.run
	f.run = func(cmd string) (modem.Response, error) {
		if cmd == "ATD10086;" {
			return modem.Response{}, &modem.CommandError{Command: cmd, Final: "ERROR"}
		}
		return base(cmd)
	}
	if call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio); call != nil || err == nil || strings.Contains(err.Error(), "10086") || slices.Contains(f.commands, "ATH") {
		t.Fatal("reported raw modem failure or sent hangup after dial rejection")
	}
}

func TestSIPOutboundTransientCLCCFailure(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outActive})
	base := f.run
	injected := false
	f.run = func(cmd string) (modem.Response, error) {
		if cmd == "AT+CLCC" && !injected && slices.Contains(f.commands, "ATD10086;") {
			injected = true
			return modem.Response{}, context.DeadlineExceeded
		}
		return base(cmd)
	}
	call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio)
	if call == nil || err != nil || !injected {
		t.Fatalf("lost outgoing call after one failed CLCC read: %v %v", f.commands, err)
	}
	_ = call.Close()
}

func TestSIPOutboundCancelWhileAlertingBlocked(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outAlerting}, []string{outAlerting})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	block := make(chan struct{})
	defer close(block)
	stuck := make(chan struct{})
	_, err := s.dialCellularSIP(ctx, cfg, f.entry.ID, "10086", audio, func() {
		cancel()
		select {
		case <-block:
		case <-time.After(time.Second):
			close(stuck)
		}
	})
	if !errors.Is(err, context.Canceled) || !slices.Contains(f.commands, "ATH") {
		t.Fatalf("cancel during ringback: %v %v", f.commands, err)
	}
	select {
	case <-stuck:
		t.Fatal("blocked SIP transport kept the modem call active after cancellation")
	default:
	}
}

func TestSIPOutboundInternational(t *testing.T) {
	for _, tc := range []struct{ number, row string }{
		{"+12025550171", `+CLCC: 3,0,0,0,0,"12025550171",145`},
		{"+8613800138000", `+CLCC: 3,0,0,0,0,"13800138000",129`},
		{"008613800138000", `+CLCC: 3,0,0,0,0,"+8613800138000",145`},
	} {
		s, f, cfg, audio := outboundFixture(t, nil, nil, []string{tc.row})
		base := f.run
		f.run = func(cmd string) (modem.Response, error) {
			if cmd == "ATD"+tc.number+";" {
				return modem.Response{Final: "OK"}, nil
			}
			return base(cmd)
		}
		call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, tc.number, audio)
		if err != nil {
			t.Fatal(err)
		}
		_ = call.Close()
	}
}

func TestSIPOutboundValidatesIdentityBeforeHangup(t *testing.T) {
	s, f, cfg, audio := outboundFixture(t, nil, nil, []string{outActive}, []string{outActive})
	call, err := s.dialCellularSIP(t.Context(), cfg, f.entry.ID, "10086", audio)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	base := f.run
	f.run = func(cmd string) (modem.Response, error) {
		r, err := base(cmd)
		if cmd == "AT+CLCC" {
			f.entry.Snapshot.ICCID = "new-sim"
		}
		return r, err
	}
	if err := call.Hangup(t.Context()); err == nil || slices.Contains(f.commands, "ATH") {
		t.Fatalf("hung up after identity changed: %v %v", f.commands, err)
	}
}
