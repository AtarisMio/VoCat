package server

import (
	"context"
	"encoding/csv"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vocat/internal/cellularpcm"
	"vocat/internal/modem"
	"vocat/internal/store"
)

const cellularCallQueryTimeout = 2 * time.Second

// Only one browser or SIP call can own native USB voice audio at a time.
var cellularMediaOwner sync.Mutex

type cellularVoiceCall struct {
	index      string
	direction  int
	state      int
	multiparty bool
	number     string
	numberType string
}

type cellularMediaBinding struct {
	audio      cellularpcm.Device
	physicalID string
	call       cellularVoiceCall
}

type cellularCallAT = func(context.Context, string) (modem.Response, error)

func (s *Server) cellularAT(physicalID string) cellularCallAT {
	return func(ctx context.Context, command string) (modem.Response, error) {
		return s.devices.ExecuteAT(ctx, physicalID, command)
	}
}

func (s *Server) withCellularCallAT(ctx context.Context, physicalID string, run func(cellularCallAT) error) error {
	if controller, ok := s.devices.(interface {
		WithCellularCallAT(context.Context, string, func(cellularCallAT) error) error
	}); ok {
		return controller.WithCellularCallAT(ctx, physicalID, run)
	}
	return run(s.cellularAT(physicalID))
}

func (s *Server) cellularCallAudioAvailable(config store.Device) bool {
	_, _, err := s.cellularAudioDevice(config)
	return err == nil
}

func (s *Server) cellularAudioDevice(config store.Device) (cellularpcm.Device, string, error) {
	entry, physicalID, present := s.physicalForConfig(config)
	if !present || entry.Candidate.USBPath == "" {
		return cellularpcm.Device{}, "", errors.New("the configured modem has no live USB identity")
	}
	if config.USBPath != "" {
		expected, err := filepath.EvalSymlinks(config.USBPath)
		live, liveErr := filepath.EvalSymlinks(entry.Candidate.USBPath)
		if err != nil || liveErr != nil || expected != live {
			return cellularpcm.Device{}, "", errors.New("the discovered modem does not match the configured USB device")
		}
	}
	audio, err := cellularpcm.Resolve(entry.Candidate.USBPath, config.AudioDevice)
	if err != nil {
		return cellularpcm.Device{}, "", err
	}
	return audio, physicalID, nil
}

// prepareCellularCallAudio routes modem voice to its verified USB sound card
// before an explicitly audio-enabled native call is dialed or answered.
func (s *Server) prepareCellularCallAudio(ctx context.Context, config store.Device, physicalID string) error {
	return s.prepareCellularCallAudioWithAT(ctx, config, physicalID, s.cellularAT(physicalID))
}

func (s *Server) prepareCellularCallAudioWithAT(ctx context.Context, config store.Device, physicalID string, execute cellularCallAT) error {
	audio, currentID, err := s.cellularAudioDevice(config)
	if err != nil {
		return err
	}
	if currentID != physicalID {
		return errors.New("the configured modem changed before the call")
	}
	if err := enableCellularPCM(ctx, execute); err != nil {
		return err
	}
	return audio.Validate()
}

func enableCellularPCM(ctx context.Context, execute cellularCallAT) error {
	ctx, cancel := context.WithTimeout(ctx, cellularCallQueryTimeout)
	defer cancel()
	mode, err := cellularPCMMode(ctx, execute)
	if err != nil {
		return err
	}
	if mode == "1,2" {
		return nil
	}
	if !strings.HasPrefix(mode, "0,") {
		return errors.New("the modem already routes calls to a different audio interface")
	}
	response, err := execute(ctx, "AT+QPCMV=1,2")
	if err != nil || !strings.EqualFold(strings.TrimSpace(response.Final), "OK") {
		return errors.New("the modem rejected USB voice routing")
	}
	mode, err = cellularPCMMode(ctx, execute)
	if err != nil || mode != "1,2" {
		return errors.New("the modem did not confirm USB voice routing")
	}
	return nil
}

func cellularPCMMode(ctx context.Context, execute cellularCallAT) (string, error) {
	response, err := execute(ctx, "AT+QPCMV?")
	if err == nil && strings.EqualFold(strings.TrimSpace(response.Final), "OK") {
		for _, line := range response.Lines {
			value, matches := strings.CutPrefix(strings.TrimSpace(line), "+QPCMV:")
			if !matches {
				continue
			}
			mode := strings.Join(strings.Fields(value), "")
			switch mode {
			case "0,0", "0,1", "0,2", "1,0", "1,1", "1,2":
				return mode, nil
			}
		}
	}
	return "", errors.New("the modem USB voice routing could not be verified")
}

func (s *Server) cellularMediaBinding(ctx context.Context, config store.Device, callID string) (cellularMediaBinding, error) {
	audio, physicalID, err := s.cellularAudioDevice(config)
	if err != nil {
		return cellularMediaBinding{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cellularCallQueryTimeout)
	defer cancel()
	mode, err := cellularPCMMode(ctx, s.cellularAT(physicalID))
	if err != nil || mode != "1,2" {
		return cellularMediaBinding{}, errors.New("the modem is not routing call audio to USB")
	}
	response, err := s.devices.ExecuteAT(ctx, physicalID, "AT+CLCC")
	if err != nil {
		return cellularMediaBinding{}, errors.New("the modem call identity could not be verified")
	}
	call, err := activeCellularVoiceCall(response, callID)
	if err != nil {
		return cellularMediaBinding{}, err
	}
	return cellularMediaBinding{audio: audio, physicalID: physicalID, call: call}, nil
}

func (s *Server) watchCellularMedia(ctx context.Context, cancel context.CancelFunc, binding cellularMediaBinding) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.cellularMediaStillMatches(ctx, binding) {
				cancel()
				return
			}
		}
	}
}

func (s *Server) cellularMediaStillMatches(ctx context.Context, binding cellularMediaBinding) bool {
	if binding.audio.Validate() != nil {
		return false
	}
	check, stop := context.WithTimeout(ctx, cellularCallQueryTimeout)
	defer stop()
	response, err := s.devices.ExecuteAT(check, binding.physicalID, "AT+CLCC")
	if err != nil {
		return false
	}
	current, err := activeCellularVoiceCall(response, binding.call.index)
	return err == nil && current == binding.call
}

func activeCellularVoiceCall(response modem.Response, callID string) (cellularVoiceCall, error) {
	calls, err := readCellularVoiceCalls(response)
	if err != nil {
		return cellularVoiceCall{}, err
	}
	var active cellularVoiceCall
	for _, call := range calls {
		if call.state != 0 {
			continue
		}
		if active.index != "" || call.multiparty {
			return cellularVoiceCall{}, errors.New("the modem has shared native call audio")
		}
		active = call
	}
	if active.index == "" || active.index != callID {
		return cellularVoiceCall{}, errors.New("the requested native voice call is not active")
	}
	return active, nil
}

func readCellularVoiceCalls(response modem.Response) ([]cellularVoiceCall, error) {
	if !strings.EqualFold(strings.TrimSpace(response.Final), "OK") {
		return nil, errors.New("the modem did not confirm its current calls")
	}
	var calls []cellularVoiceCall
	indices := make(map[int]struct{})
	for _, raw := range response.Lines {
		value, matches := strings.CutPrefix(strings.TrimSpace(raw), "+CLCC:")
		if !matches {
			continue
		}
		csvLine := csv.NewReader(strings.NewReader(value))
		csvLine.TrimLeadingSpace = true
		fields, err := csvLine.Read()
		if err != nil || len(fields) < 5 {
			return nil, errors.New("the modem returned a malformed call")
		}
		var values [5]int
		for i := range values {
			values[i], err = strconv.Atoi(strings.TrimSpace(fields[i]))
			if err != nil {
				return nil, errors.New("the modem returned a malformed call")
			}
		}
		index, direction, state, mode, multiparty := values[0], values[1], values[2], values[3], values[4]
		if index < 1 || direction < 0 || direction > 1 || state < 0 || state > 5 || mode < 0 || multiparty < 0 || multiparty > 1 {
			return nil, errors.New("the modem returned an invalid call")
		}
		if _, exists := indices[index]; exists {
			return nil, errors.New("the modem returned duplicate call identities")
		}
		indices[index] = struct{}{}
		if mode != 0 {
			continue
		}
		call := cellularVoiceCall{index: strconv.Itoa(index), direction: direction, state: state, multiparty: multiparty != 0}
		if len(fields) > 5 {
			call.number = strings.TrimSpace(fields[5])
		}
		if len(fields) > 6 {
			call.numberType = strings.TrimSpace(fields[6])
		}
		calls = append(calls, call)
	}
	return calls, nil
}
