package server

import (
	"errors"
	"net/http"

	"vocat/internal/sipbridge/yakpush"
)

// Only the authenticated HTTPS UI can enroll a new receiver or issue a
// capability URL. The public callback accepts none of these operations.
func (s *Server) handleYakDevices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireYakPushSession(w, r) {
		return
	}
	var view yakpush.ReceiversView
	var err error
	switch r.Method {
	case http.MethodGet:
		view, err = s.yakPushSettings.Receivers()
	case http.MethodPut:
		var p struct {
			ID         string    `json:"id"`
			Name       string    `json:"name"`
			Calls      *bool     `json:"calls_enabled"`
			SMS        *bool     `json:"sms_enabled"`
			Preview    *bool     `json:"preview_body"`
			Extensions *[]string `json:"extensions"`
			Config     string    `json:"config_json"`
		}
		if s.decodeJSON(w, r, &p) != nil || p.Calls == nil || p.SMS == nil || p.Preview == nil || p.Extensions == nil {
			err = yakpush.ErrReceiver
			break
		}
		view, err = s.yakPushSettings.UpdateReceiver(yakpush.ReceiverOptions{ID: p.ID, Name: p.Name, CallsEnabled: *p.Calls, SMSEnabled: *p.SMS, PreviewBody: *p.Preview, Extensions: *p.Extensions}, p.Config)
	case http.MethodPost:
		var p struct {
			ID     string `json:"id"`
			Action string `json:"action"`
		}
		if s.decodeJSON(w, r, &p) != nil || p.ID == "" {
			err = yakpush.ErrReceiver
			break
		}
		view, err = s.yakPushSettings.ReceiverAction(p.ID, p.Action)
	default:
		w.Header().Set("Allow", "GET, PUT, POST")
		writeError(w, 405, "method_not_allowed", "method not allowed")
		return
	}
	switch {
	case err == nil:
		writeJSON(w, 200, map[string]any{"data": view})
	case errors.Is(err, yakpush.ErrReceiverNotFound):
		writeError(w, 404, "yak_device_not_found", "unknown receiver")
	case errors.Is(err, yakpush.ErrDuplicate):
		writeError(w, 409, "duplicate_yak_device", "receiver already registered")
	case errors.Is(err, yakpush.ErrReceiverLimit):
		writeError(w, 409, "yak_device_limit", "receiver limit reached")
	case errors.Is(err, yakpush.ErrCallbackUnavailable):
		writeError(w, 409, "yak_callback_unavailable", "callback unavailable")
	case errors.Is(err, yakpush.ErrReceiver), errors.Is(err, yakpush.ErrInvalidDeviceExport):
		writeError(w, 400, "invalid_yak_device", "invalid receiver")
	default:
		writeError(w, 503, "yak_push_unavailable", "receiver service unavailable")
	}
}
