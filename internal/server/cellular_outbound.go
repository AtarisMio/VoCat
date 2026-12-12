package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

var (
	errSIPDialUnavailable = errors.New("the selected cellular line is not available")
	errSIPDialFailed      = errors.New("the modem did not confirm the outgoing call")
)

// Unlike the web keypad, a remote extension cannot issue MMI codes, short
// emergency numbers, post-dial commands or arbitrary AT command suffixes.
func validSIPDialNumber(number string) bool {
	digits, international := strings.CutPrefix(number, "+")
	if len(digits) < 5 || len(digits) > 15 || international && digits[0] == '0' {
		return false
	}
	for i := range digits {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	if international {
		digits = strings.TrimPrefix(digits, "86")
	} else {
		digits = strings.TrimPrefix(digits, "0086")
	}
	return len(strings.TrimLeft(digits, "0")) >= 5
}

// DialCellularSIP returns only an active call. ctx must cover the lifetime of
// the bridge. The bridge owns Hangup and Close after a successful return.
func (s *Server) DialCellularSIP(ctx context.Context, deviceID, number string, onAlerting ...func()) (*CellularSIPCall, error) {
	if s.store == nil || s.devices == nil || deviceID == "" || !validSIPDialNumber(number) {
		return nil, errSIPDialUnavailable
	}
	cfg, err := s.store.Device(ctx, deviceID)
	if err != nil || !pinnedEC20(cfg) {
		return nil, errSIPDialUnavailable
	}
	audio, id, err := s.cellularAudioDevice(cfg)
	if err != nil {
		return nil, errSIPDialUnavailable
	}
	return s.dialCellularSIP(ctx, cfg, id, number, verifiedCellularSIPAudio{audio}, onAlerting...)
}

// Keep the physical identity checks on State, CallMedia and Hangup too. A
// reconnect can reuse the same USB port, card index and even a CLCC index.
type outboundSIPAudio struct {
	cellularSIPAudio
	server                        *Server
	config                        store.Device
	physicalID, generation, iccid string
}

func (a outboundSIPAudio) validate(dialing bool) error {
	d, id, ok := a.server.physicalForConfig(a.config)
	if !ok || id != a.physicalID || !d.Discovered || d.Candidate.USBGeneration != a.generation ||
		d.Snapshot == nil || d.Snapshot.ICCID != a.iccid {
		return errSIPDialUnavailable
	}
	if dialing {
		snapshot := d.Snapshot
		if d.Candidate.DiscoveryIssue != "" || !snapshot.Responsive ||
			!snapshot.SIMReady || snapshot.FlightMode || snapshot.RadioOff ||
			(snapshot.RegistrationStatus != 1 && snapshot.RegistrationStatus != 5) {
			return errSIPDialUnavailable
		}
		if reason, _ := device.CellularRadioPolicy(snapshot); reason != "" {
			return errSIPDialUnavailable
		}
	}
	return a.cellularSIPAudio.Validate()
}

func (a outboundSIPAudio) Validate() error { return a.validate(false) }

func (s *Server) dialCellularSIP(ctx context.Context, cfg store.Device, physicalID, number string, audio cellularSIPAudio, onAlerting ...func()) (*CellularSIPCall, error) {
	if !pinnedEC20(cfg) || !validSIPDialNumber(number) || s.callTransport(cfg.ID) != "cellular" {
		return nil, errSIPDialUnavailable
	}
	entry, id, ok := s.physicalForConfig(cfg)
	if !ok || id != physicalID || entry.Snapshot == nil || entry.Snapshot.ICCID == "" {
		return nil, errSIPDialUnavailable
	}
	pinned := outboundSIPAudio{audio, s, cfg, id, entry.Candidate.USBGeneration, entry.Snapshot.ICCID}
	setup, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := pinned.validate(true); err != nil {
		return nil, err
	}
	if !s.supportsCLCC(setup, id) || !cellularMediaOwner.TryLock() {
		return nil, errSIPDialUnavailable
	}
	call := newCellularSIPCall(ctx, s, cfg, id, cellularVoiceCall{}, pinned)
	call.claimed = true

	err := s.withCellularCallAT(setup, id, func(execute cellularCallAT) error {
		if err := checkSIPDialIdle(setup, execute); err != nil {
			return err
		}
		if err := pinned.validate(true); err != nil {
			return err
		}
		if err := enableCellularPCM(setup, execute); err != nil {
			return err
		}
		if err := checkSIPDialIdle(setup, execute); err != nil {
			return err
		}
		if err := pinned.validate(true); err != nil {
			return err
		}
		if err := setup.Err(); err != nil {
			return err
		}
		return call.startSIPDial(setup, execute, number)
	})
	if err == nil {
		err = call.waitSIPDial(setup, onAlerting)
	}
	if err != nil {
		if call.ID != "" && !errors.Is(err, errCellularAnswerTarget) {
			cleanup, stop := context.WithTimeout(context.Background(), cellularCallQueryTimeout)
			_ = call.Hangup(cleanup)
			stop()
		}
		_ = call.Close()
		return nil, err
	}
	return call, nil
}

func checkSIPDialIdle(ctx context.Context, execute cellularCallAT) error {
	calls, err := readCellularVoiceSnapshot(ctx, execute)
	if err != nil || len(calls) != 0 {
		return errSIPDialUnavailable
	}
	return nil
}

func outboundProgress(prev, next int) bool {
	return next == 0 || prev == 2 && next == 2 || (prev == 2 || prev == 3) && next == 3
}

func matchesSIPDialNumber(number string, current cellularVoiceCall) bool {
	if current.number == number {
		return true
	}
	// Some modems report the international prefix via TON instead of '+'.
	if current.numberType == "145" && !strings.HasPrefix(current.number, "+") {
		current.number = "+" + current.number
	}
	canonical := func(n string) string {
		if digits, ok := strings.CutPrefix(n, "00"); ok {
			n = "+" + digits
		}
		return strings.TrimPrefix(n, "+86")
	}
	return validSIPDialNumber(current.number) && canonical(number) == canonical(current.number)
}

// Keep the modem lock through the first positive CLCC match. Even when the
// INVITE is cancelled during ATD, the modem may already be placing the call.
func (call *CellularSIPCall) startSIPDial(ctx context.Context, execute cellularCallAT, number string) error {
	response, dialErr := execute(ctx, "ATD"+number+";")
	var rejected *modem.CommandError
	if errors.As(dialErr, &rejected) || dialErr == nil && !response.OK() {
		return errSIPDialFailed
	}
	check, stop := context.WithTimeout(context.WithoutCancel(ctx), cellularCallQueryTimeout)
	defer stop()
	for {
		if err := call.audio.Validate(); err != nil {
			return err
		}
		calls, err := readCellularVoiceSnapshot(check, execute)
		if err != nil && (!errors.Is(err, context.DeadlineExceeded) || check.Err() != nil) {
			return errSIPDialFailed
		}
		if len(calls) > 0 {
			c := calls[0]
			if len(calls) != 1 || c.direction != 0 || c.multiparty || !outboundProgress(2, c.state) || !matchesSIPDialNumber(number, c) {
				return errCellularAnswerTarget
			}
			call.identity, call.ID, call.Caller = c, c.index, c.number
			if dialErr != nil {
				return errSIPDialFailed
			}
			return nil
		}
		select {
		case <-check.Done():
			return errSIPDialFailed
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (call *CellularSIPCall) waitSIPDial(ctx context.Context, onAlerting []func()) error {
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if call.identity.state == 0 {
			if err := call.audio.Validate(); err != nil {
				return err
			}
			call.answered = true
			return nil
		}
		if call.identity.state == 3 && len(onAlerting) > 0 && onAlerting[0] != nil {
			// Serialize 180 before 200, but a blocked SIP socket must not
			// prevent cancellation from cleaning up the modem.
			done := make(chan struct{})
			go func(alert func()) {
				defer close(done)
				alert()
			}(onAlerting[0])
			onAlerting = nil
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		current, found, err := call.current(ctx)
		if err != nil {
			return err
		}
		if !found || !outboundProgress(call.identity.state, current.state) {
			return errCellularAnswerTarget
		}
		call.identity = current
	}
}
