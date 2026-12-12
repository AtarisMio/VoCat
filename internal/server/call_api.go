package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

const maxCallDuration = 10 * time.Minute

var (
	errCellularAnswerCallList = errors.New("the modem call list could not be confirmed")
	errCellularAnswerTarget   = errors.New("the identified incoming cellular voice call cannot be isolated for answer")
	errCellularAnswerAudio    = errors.New("browser audio is unavailable")
)

func (s *Server) handleCalls(w http.ResponseWriter, r *http.Request, config store.Device, physicalID string) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	transport := s.callTransport(config.ID)
	result := map[string]any{
		"device_id":               config.ID,
		"transport":               transport,
		"browser_audio_available": s.browserCallAudioAvailable(config, transport),
	}
	if transport == "vowifi" {
		controller, ok := s.vowifi.(VoWiFiCallController)
		if !ok {
			writeError(w, http.StatusNotImplemented, "vowifi_voice_unavailable", "the active VoWiFi IMS session does not expose voice-call signalling")
			return true
		}
		calls, err := controller.Calls(config.ID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "vowifi_call_failed", err.Error())
			return true
		}
		if calls == nil {
			calls = []vowifi.Call{}
		}
		result["calls"] = calls
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
		return true
	}
	// Firmware without a call-list implementation answers AT+CLCC with a
	// vendor "command not recognized" error. Surface an explicit capability
	// answer instead of spending a control-channel round trip per request.
	if !s.supportsCLCC(r.Context(), physicalID) {
		writeError(w, http.StatusNotImplemented, "clcc_unsupported",
			"this modem firmware does not implement the call list query (AT+CLCC)")
		return true
	}
	response, err := s.devices.ExecuteAT(r.Context(), physicalID, "AT+CLCC")
	if err != nil {
		s.writeDeviceError(w, err)
		return true
	}
	s.callProgress.observe(s.logger, config.ID, response)
	result["calls"] = parseCLCC(response)
	result["raw"] = response.Text()
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
	return true
}

func (s *Server) handleCallAction(w http.ResponseWriter, r *http.Request, config store.Device, physicalID, action string) bool {
	if !requireMethod(w, r, http.MethodPost) {
		return true
	}
	command := ""
	duration := time.Duration(0)
	number := ""
	callID := ""
	expectedTransport := ""
	requireBrowserAudio := false
	switch action {
	case "dial":
		var request struct {
			Number              string `json:"number"`
			DurationSeconds     int    `json:"duration_seconds"`
			Transport           string `json:"transport"`
			RequireBrowserAudio bool   `json:"require_browser_audio"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		number = strings.TrimSpace(request.Number)
		if !validDialNumber(number) {
			writeError(w, http.StatusBadRequest, "invalid_number", "phone number is invalid")
			return true
		}
		duration = time.Duration(request.DurationSeconds) * time.Second
		if duration < 0 || duration > maxCallDuration {
			writeError(w, http.StatusBadRequest, "invalid_duration", "duration_seconds must be 0 (no automatic hang-up) or between 1 and 600")
			return true
		}
		expectedTransport = request.Transport
		requireBrowserAudio = request.RequireBrowserAudio
		command = "ATD" + number + ";"
	case "answer":
		var request struct {
			CallID              string `json:"call_id"`
			Transport           string `json:"transport"`
			RequireBrowserAudio bool   `json:"require_browser_audio"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
		expectedTransport = request.Transport
		requireBrowserAudio = request.RequireBrowserAudio
		command = "ATA"
	case "hangup":
		var request struct {
			CallID    string `json:"call_id"`
			Transport string `json:"transport"`
		}
		if err := s.decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return true
		}
		callID = strings.TrimSpace(request.CallID)
		expectedTransport = request.Transport
		command = "ATH"
	default:
		writeError(w, http.StatusNotFound, "not_found", "call action not found")
		return true
	}

	expectedTransport = strings.TrimSpace(expectedTransport)
	if expectedTransport != "" && expectedTransport != "vowifi" && expectedTransport != "cellular" {
		writeError(w, http.StatusBadRequest, "invalid_call_transport", "transport must be vowifi or cellular")
		return true
	}
	transport := s.callTransport(config.ID)
	if expectedTransport != "" && expectedTransport != transport {
		writeError(w, http.StatusConflict, "call_transport_changed", "the requested call transport is no longer available")
		return true
	}
	if requireBrowserAudio && !s.browserCallAudioAvailable(config, transport) {
		writeError(w, http.StatusConflict, "call_media_unavailable", "browser audio is unavailable on the current call transport")
		return true
	}
	if transport == "vowifi" {
		controller, ok := s.vowifi.(VoWiFiCallController)
		if !ok {
			writeError(w, http.StatusNotImplemented, "vowifi_voice_unavailable", "the active VoWiFi IMS session does not expose voice-call signalling")
			return true
		}
		var result any
		var err error
		switch action {
		case "dial":
			result, err = controller.DialCall(r.Context(), config.ID, number)
		case "answer":
			callID, err = resolveVoWiFiCallID(controller, config.ID, callID, "ringing")
			if err == nil {
				result, err = controller.AnswerCall(r.Context(), config.ID, callID)
			}
		case "hangup":
			callID, err = resolveVoWiFiCallID(controller, config.ID, callID, "")
			if err == nil {
				err = controller.HangupCall(r.Context(), config.ID, callID)
			}
		}
		if err != nil {
			s.logger.Warn("VoWiFi call operation failed",
				"category", "call", "event", "call."+action,
				"device_id", config.ID, "number", number, "call_id", callID,
				"transport", transport, "raw_error", err,
			)
			writeError(w, http.StatusBadGateway, "vowifi_call_failed", err.Error())
			return true
		}
		if action == "dial" {
			if call, ok := result.(vowifi.Call); ok {
				callID = call.ID
			}
			if duration > 0 {
				go s.hangupVoWiFiAfter(config.ID, callID, duration)
			}
		}
		s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
		writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]any{
			"accepted": true, "action": action, "number": number, "call_id": callID,
			"duration_seconds": int(duration / time.Second), "transport": transport, "call": result,
		}})
		return true
	}
	operationContext, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if action == "dial" && requireBrowserAudio && !s.prepareBrowserCellularDial(operationContext, w, config, physicalID) {
		return true
	}
	if action == "hangup" && expectedTransport == "cellular" && callID != "" {
		calls, ok := s.cellularCallListForAction(operationContext, w, physicalID)
		if !ok {
			return true
		}
		// ATH ends calls at modem scope. Use it only if the requested index
		// identifies the sole non-conference voice call.
		if len(calls) != 1 || calls[0].index != callID || calls[0].multiparty {
			writeError(w, http.StatusConflict, "cellular_call_unconfirmed", "the identified cellular voice call cannot be isolated for hangup")
			return true
		}
	}
	var response modem.Response
	var err error
	if action == "answer" && (callID != "" || requireBrowserAudio) {
		response, callID, err = s.answerIdentifiedCellularCall(operationContext, config, physicalID, callID, requireBrowserAudio)
	} else {
		response, err = s.devices.ExecuteAT(operationContext, physicalID, command)
	}
	if err != nil {
		switch {
		case errors.Is(err, errCellularAnswerCallList):
			writeError(w, http.StatusConflict, "call_list_unavailable", err.Error())
		case errors.Is(err, errCellularAnswerTarget):
			writeError(w, http.StatusConflict, "cellular_call_unconfirmed", err.Error())
		case errors.Is(err, errCellularAnswerAudio):
			writeError(w, http.StatusConflict, "call_media_unavailable", err.Error())
		default:
			s.writeDeviceError(w, err)
		}
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(response.Final), "OK") {
		s.logger.Warn("cellular call operation rejected",
			"category", "call", "event", "call."+action,
			"device_id", config.ID, "number", number, "transport", transport,
			"modem_final", response.Final, "raw_response", response.Text(),
		)
		writeError(w, http.StatusBadGateway, "call_rejected", "modem did not accept the call action")
		return true
	}
	if action == "dial" {
		if duration > 0 {
			go s.hangupAfter(config.ID, physicalID, duration)
		}
	}
	s.recordAudit(r.Context(), "admin", "call."+action, "device", config.ID, "success", transport)
	result := map[string]any{
		"accepted": true, "action": action, "number": number,
		"duration_seconds": int(duration / time.Second), "transport": transport,
	}
	if action == "answer" && callID != "" {
		result["call_id"] = callID
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": result})
	return true
}

func (s *Server) answerIdentifiedCellularCall(ctx context.Context, config store.Device, physicalID, callID string, browserAudio bool) (modem.Response, string, error) {
	if !s.supportsCLCC(ctx, physicalID) {
		return modem.Response{}, "", errCellularAnswerCallList
	}
	var response modem.Response
	var answeredID string
	run := func(execute cellularCallAT) error {
		call, err := readRingingCellularCall(ctx, execute, callID)
		if err != nil {
			return err
		}
		if browserAudio {
			if err := s.prepareCellularCallAudioWithAT(ctx, config, physicalID, execute); err != nil {
				return fmt.Errorf("%w: %w", errCellularAnswerAudio, err)
			}
		}
		current, err := readRingingCellularCall(ctx, execute, call.index)
		if err != nil {
			return err
		}
		if current != call {
			return errCellularAnswerTarget
		}
		// ATA acts on the modem's foreground call. The two snapshots must
		// describe the same sole incoming call before it is safe to answer.
		response, err = execute(ctx, "ATA")
		answeredID = call.index
		return err
	}
	err := s.withCellularCallAT(ctx, physicalID, run)
	return response, answeredID, err
}

func readCellularVoiceSnapshot(ctx context.Context, execute cellularCallAT) ([]cellularVoiceCall, error) {
	response, err := execute(ctx, "AT+CLCC")
	if err != nil {
		return nil, err
	}
	calls, err := readCellularVoiceCalls(response)
	if err != nil {
		return nil, errCellularAnswerCallList
	}
	return calls, nil
}

func readRingingCellularCall(ctx context.Context, execute cellularCallAT, callID string) (cellularVoiceCall, error) {
	calls, err := readCellularVoiceSnapshot(ctx, execute)
	if err != nil {
		return cellularVoiceCall{}, err
	}
	return onlyRingingCellularCall(calls, callID)
}

func onlyRingingCellularCall(calls []cellularVoiceCall, callID string) (cellularVoiceCall, error) {
	if len(calls) != 1 {
		return cellularVoiceCall{}, errCellularAnswerTarget
	}
	call := calls[0]
	if call.direction != 1 || call.state != 4 || call.multiparty || (callID != "" && call.index != callID) {
		return cellularVoiceCall{}, errCellularAnswerTarget
	}
	return call, nil
}

// browserCallAudioAvailable reports transport capability before dialing. The
// call itself can still fail to negotiate a compatible media stream.
func (s *Server) browserCallAudioAvailable(config store.Device, transport string) bool {
	if transport == "vowifi" {
		_, supportsCalls := s.vowifi.(VoWiFiCallController)
		_, supportsMedia := s.vowifi.(VoWiFiCallMediaController)
		return supportsCalls && supportsMedia
	}
	return s.cellularCallAudioAvailable(config)
}

func (s *Server) prepareBrowserCellularDial(ctx context.Context, w http.ResponseWriter, config store.Device, physicalID string) bool {
	calls, ok := s.cellularCallListForAction(ctx, w, physicalID)
	if !ok {
		return false
	}
	if len(calls) != 0 {
		writeError(w, http.StatusConflict, "cellular_call_in_progress", "a cellular voice call is already in progress")
		return false
	}
	if err := s.prepareCellularCallAudio(ctx, config, physicalID); err != nil {
		writeError(w, http.StatusConflict, "call_media_unavailable", err.Error())
		return false
	}
	return true
}

func (s *Server) cellularCallListForAction(ctx context.Context, w http.ResponseWriter, physicalID string) ([]cellularVoiceCall, bool) {
	if !s.supportsCLCC(ctx, physicalID) {
		writeError(w, http.StatusConflict, "call_list_unavailable", "the modem cannot identify an active cellular voice call")
		return nil, false
	}
	response, err := s.devices.ExecuteAT(ctx, physicalID, "AT+CLCC")
	if err != nil {
		s.writeDeviceError(w, err)
		return nil, false
	}
	calls, err := readCellularVoiceCalls(response)
	if err != nil {
		writeError(w, http.StatusConflict, "call_list_unavailable", "the modem call list could not be confirmed")
		return nil, false
	}
	return calls, true
}

func resolveVoWiFiCallID(controller VoWiFiCallController, deviceID, id, requiredState string) (string, error) {
	if id != "" {
		return id, nil
	}
	calls, err := controller.Calls(deviceID)
	if err != nil {
		return "", err
	}
	for _, call := range calls {
		if call.State != "ended" && call.State != "failed" && (requiredState == "" || call.State == requiredState) {
			return call.ID, nil
		}
	}
	return "", errors.New("no matching active call")
}

func (s *Server) hangupVoWiFiAfter(deviceID, callID string, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	<-timer.C
	controller, ok := s.vowifi.(VoWiFiCallController)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := controller.HangupCall(ctx, deviceID, callID); err != nil {
		s.logger.Warn("automatic VoWiFi call hangup failed", "device_id", deviceID, "call_id", callID, "error", err)
	}
}

// supportsCLCC reports whether the device firmware implements AT+CLCC.
// Managers that resolve the chipset profile answer from it; controllers
// without the capability (tests, SIM readers) keep the historical polling
// behavior for every device.
//
// A controller that cannot take its device lock in time reports the
// capability as available: the caller then performs the ordinary AT command
// and sees the modem's own answer, which is no worse than the previous
// unconditional query.
func (s *Server) supportsCLCC(ctx context.Context, deviceID string) bool {
	if capability, ok := s.devices.(interface {
		SupportsCLCC(context.Context, string) (bool, error)
	}); ok {
		supported, err := capability.SupportsCLCC(ctx, deviceID)
		if err != nil {
			return true
		}
		return supported
	}
	return true
}

func (s *Server) callTransport(deviceID string) string {
	if s.vowifi != nil {
		// Enabled is only the desired card policy. Calls can use IMS only after
		// registration has actually completed; otherwise keep using the modem's
		// circuit-switched call path instead of routing into an unavailable IMS
		// session.
		if state, err := s.vowifi.State(deviceID); err == nil && state.IMSReady {
			return "vowifi"
		}
	}
	return "cellular"
}

func (s *Server) hangupAfter(deviceID, physicalID string, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	<-timer.C
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := s.devices.ExecuteAT(ctx, physicalID, "ATH"); err != nil {
		s.logger.Warn("automatic call hangup failed", "device_id", deviceID, "error", err)
	}
}

func validDialNumber(value string) bool {
	if len(value) < 2 || len(value) > 32 {
		return false
	}
	for index, character := range value {
		if character >= '0' && character <= '9' || (index == 0 && character == '+') || character == '*' || character == '#' {
			continue
		}
		return false
	}
	return true
}

func parseCLCC(response modem.Response) []map[string]any {
	result := make([]map[string]any, 0)
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "+CLCC:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(strings.TrimPrefix(line, "+CLCC:")), ",")
		if len(fields) < 5 {
			continue
		}
		integer := func(index int) int {
			value, _ := strconv.Atoi(strings.TrimSpace(fields[index]))
			return value
		}
		call := map[string]any{
			"index": integer(0), "direction": integer(1), "state": integer(2),
			"mode": integer(3), "multiparty": integer(4), "raw": line,
		}
		if len(fields) > 5 {
			call["number"] = strings.Trim(strings.TrimSpace(fields[5]), `"`)
		}
		result = append(result, call)
	}
	return result
}
