package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"vocat/internal/cellularpcm"
	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

const nativeSIPAnswerTimeout = 3 * time.Second

type cellularSIPPCM interface {
	vowifi.CallMedia
	Close() error
}

type cellularSIPAudio interface {
	Validate() error
	Open(context.Context) (cellularSIPPCM, error)
}

type verifiedCellularSIPAudio struct{ cellularpcm.Device }

func (audio verifiedCellularSIPAudio) Open(ctx context.Context) (cellularSIPPCM, error) {
	return cellularpcm.Open(ctx, audio.Device)
}

// CellularSIPCall controls one verified call on the configured modem.
type CellularSIPCall struct {
	DeviceID string
	ID       string
	Caller   string

	server     *Server
	physicalID string
	identity   cellularVoiceCall
	audio      cellularSIPAudio
	lifetime   context.Context
	cancel     context.CancelFunc

	mu       sync.Mutex
	answered bool
	claimed  bool
	finished bool
	closed   bool
	media    cellularSIPPCM
}

func newCellularSIPCall(ctx context.Context, server *Server, config store.Device, physicalID string, call cellularVoiceCall, audio cellularSIPAudio) *CellularSIPCall {
	lifetime, cancel := context.WithCancel(ctx)
	return &CellularSIPCall{
		DeviceID: config.ID, ID: call.index, Caller: call.number,
		server: server, physicalID: physicalID, identity: call, audio: audio,
		lifetime: lifetime, cancel: cancel,
	}
}

// State reports ringing until the remote caller leaves or another client answers.
func (call *CellularSIPCall) State(ctx context.Context) (string, error) {
	call.mu.Lock()
	finished, answered := call.finished || call.closed, call.answered
	call.mu.Unlock()
	if finished {
		return "", nil
	}
	current, found, err := call.current(ctx)
	if err != nil || !found {
		return "", err
	}
	if current.state == 4 && !answered {
		return "ringing", nil
	}
	if current.state == 0 && answered {
		return "active", nil
	}
	return "", nil
}

// Answer claims the verified USB audio before ATA and confirms the exact call
// became active. The modem lock prevents a concurrent web answer from winning
// between the last CLCC verification and ATA.
func (call *CellularSIPCall) Answer(ctx context.Context) error {
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.closed || call.finished || call.answered || call.identity.direction != 1 {
		return errCellularAnswerTarget
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(call.lifetime, cancel)
	defer stop()
	defer cancel()
	err := call.server.withCellularCallAT(ctx, call.physicalID, func(execute cellularCallAT) error {
		if err := call.checkRinging(ctx, execute); err != nil {
			return err
		}
		if !cellularMediaOwner.TryLock() {
			return errors.New("native modem audio is already connected")
		}
		call.claimed = true
		if err := call.audio.Validate(); err != nil {
			return err
		}
		if err := enableCellularPCM(ctx, execute); err != nil {
			return err
		}
		if err := call.audio.Validate(); err != nil {
			return err
		}
		if err := call.checkRinging(ctx, execute); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		response, err := execute(ctx, "ATA")
		if err != nil {
			return err
		}
		if !response.OK() {
			return errors.New("the modem rejected incoming call answer")
		}
		call.answered = true
		return nil
	})
	if err == nil {
		err = call.waitActive(ctx)
	}
	if err != nil {
		if call.answered {
			// ATA returned OK. If the bridge went away before confirming
			// active state, tear down only the exact call we answered.
			cleanup, stopCleanup := context.WithTimeout(context.Background(), cellularCallQueryTimeout)
			_ = call.hangup(cleanup)
			stopCleanup()
		}
		call.releaseClaim()
	}
	return err
}

func (call *CellularSIPCall) checkRinging(ctx context.Context, execute cellularCallAT) error {
	current, err := readRingingCellularCall(ctx, execute, call.identity.index)
	if err != nil {
		return err
	}
	if current != call.identity {
		return errCellularAnswerTarget
	}
	return nil
}

func (call *CellularSIPCall) current(ctx context.Context) (cellularVoiceCall, bool, error) {
	if err := call.audio.Validate(); err != nil {
		return cellularVoiceCall{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, cellularCallQueryTimeout)
	defer cancel()
	calls, err := readCellularVoiceSnapshot(ctx, call.server.cellularAT(call.physicalID))
	if err != nil {
		return cellularVoiceCall{}, false, err
	}
	if len(calls) == 0 {
		return cellularVoiceCall{}, false, nil
	}
	if len(calls) != 1 || !call.matches(calls[0]) {
		return cellularVoiceCall{}, false, errCellularAnswerTarget
	}
	return calls[0], true, nil
}

func (call *CellularSIPCall) matches(current cellularVoiceCall) bool {
	current.state = call.identity.state
	return current == call.identity
}

func (call *CellularSIPCall) waitActive(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, nativeSIPAnswerTimeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, found, err := call.current(ctx)
		if err != nil {
			return err
		}
		if found {
			switch current.state {
			case 0:
				return nil
			case 4:
				// Some firmware still reports ringing immediately after ATA.
			default:
				return errCellularAnswerTarget
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// CallMedia opens the exact accepted call's PCM stream. The stream lives until
// Close, independently of the bridge's short media lookup timeout.
func (call *CellularSIPCall) CallMedia(ctx context.Context) (vowifi.CallMedia, error) {
	call.mu.Lock()
	defer call.mu.Unlock()
	if !call.answered || !call.claimed || call.finished || call.closed {
		return nil, errCellularAnswerTarget
	}
	current, found, err := call.current(ctx)
	if err != nil {
		return nil, err
	}
	if !found || current.state != 0 {
		return nil, errCellularAnswerTarget
	}
	if call.media == nil {
		call.media, err = call.audio.Open(call.lifetime)
	}
	return call.media, err
}

// Hangup declines the verified incoming call or ends the exact call this SIP
// leg answered or dialed.
func (call *CellularSIPCall) Hangup(ctx context.Context) error {
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.finished || call.closed {
		return nil
	}
	return call.hangup(ctx)
}

func (call *CellularSIPCall) hangup(ctx context.Context) error {
	if err := call.audio.Validate(); err != nil {
		return err
	}
	return call.server.withCellularCallAT(ctx, call.physicalID, func(execute cellularCallAT) error {
		calls, err := readCellularVoiceSnapshot(ctx, execute)
		if err != nil {
			return err
		}
		if len(calls) != 1 || !call.matches(calls[0]) {
			return nil
		}
		state := calls[0].state
		if call.identity.direction == 0 {
			if !outboundProgress(call.identity.state, state) {
				return nil
			}
			if err := call.audio.Validate(); err != nil {
				return err
			}
		} else if (call.answered && state != 0) || (!call.answered && state != 4) {
			return nil
		}
		response, err := execute(ctx, "ATH")
		if err != nil {
			return err
		}
		if !response.OK() {
			return errors.New("the modem rejected native call hangup")
		}
		call.finished = true
		return nil
	})
}

// Close releases this leg and its audio. Only Hangup performs a modem hangup.
func (call *CellularSIPCall) Close() error {
	call.cancel()
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.closed {
		return nil
	}
	call.closed = true
	defer call.releaseClaim()
	if call.media != nil {
		return call.media.Close()
	}
	return nil
}

func (call *CellularSIPCall) releaseClaim() {
	if call.claimed {
		call.claimed = false
		cellularMediaOwner.Unlock()
	}
}

type cellularSIPRing struct {
	physicalID string
	identity   cellularVoiceCall
}

func (s *Server) forwardCellularSIPCall(ctx context.Context, config store.Device, physicalID string, response modem.Response) {
	if s.onCellularSIPCall == nil || s.cellularSIPDevice == nil || !s.cellularSIPDevice(config.ID) {
		return
	}
	calls, err := readCellularVoiceCalls(response)
	if err != nil {
		return
	}
	ringing, err := onlyRingingCellularCall(calls, "")
	if err != nil {
		s.clearCellularSIPRing(config.ID)
		return
	}
	event := cellularSIPRing{physicalID: physicalID, identity: ringing}
	s.cellularSIPMu.Lock()
	if s.cellularSIPRings[config.ID] == event {
		s.cellularSIPMu.Unlock()
		return
	}
	audio, currentID, err := s.cellularAudioDevice(config)
	if err != nil || currentID != physicalID {
		s.cellularSIPMu.Unlock()
		return
	}
	if s.cellularSIPRings == nil {
		s.cellularSIPRings = make(map[string]cellularSIPRing)
	}
	s.cellularSIPRings[config.ID] = event
	s.cellularSIPMu.Unlock()
	s.onCellularSIPCall(newCellularSIPCall(ctx, s, config, physicalID, ringing, verifiedCellularSIPAudio{audio}))
}

func (s *Server) clearCellularSIPRing(deviceID string) {

	s.cellularSIPMu.Lock()
	delete(s.cellularSIPRings, deviceID)
	s.cellularSIPMu.Unlock()
}
