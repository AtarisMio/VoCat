package server

import (
	"context"
	"errors"
	"net/http"
	"net/netip"

	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/yakpush"
)

type yakPushTester interface {
	TestMessage(context.Context) error
	TestPreview(context.Context) error
	TestExtensionMessage(context.Context, string) error
	TestCall(context.Context) error
}

func (s *Server) handleYakPushSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"data": s.yakPushSettings.View()})
		return
	}
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	if !s.requireYakPushSession(w, r) {
		return
	}
	var request struct {
		ConfigJSON   string `json:"config_json"`
		CallsEnabled *bool  `json:"calls_enabled"`
		SMSEnabled   *bool  `json:"sms_enabled"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil || request.CallsEnabled == nil || request.SMSEnabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_yak_settings", "the YakPhone settings request is invalid")
		return
	}
	view, err := s.yakPushSettings.Save(request.ConfigJSON, *request.CallsEnabled, *request.SMSEnabled)
	if errors.Is(err, yakpush.ErrInvalidDeviceExport) || errors.Is(err, yakpush.ErrDeviceExportRequired) {
		writeError(w, http.StatusBadRequest, "invalid_yak_export", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "yak_settings_save_failed", "could not save YakPhone settings")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": view})
}

func (s *Server) handleYakPushTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodPost) || !s.requireYakPushSession(w, r) {
		return
	}
	var request struct {
		Kind      string `json:"kind"`
		Extension string `json:"extension"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil || (request.Kind != "message" && request.Kind != "call") {
		writeError(w, http.StatusBadRequest, "invalid_yak_test", "select a message or call test")
		return
	}
	if s.yakPushTester == nil {
		writeError(w, http.StatusServiceUnavailable, "yak_push_unavailable", "the local YakPhone test service is unavailable")
		return
	}
	view := s.yakPushSettings.View()
	enabled := (request.Kind == "message" && view.SMSEnabled) || (request.Kind == "call" && view.CallsEnabled)
	if view.State != "ready" || !enabled {
		writeError(w, http.StatusConflict, "yak_push_not_ready", "enable and apply the corresponding YakPhone push setting before testing")
		return
	}
	var err error
	if request.Kind == "message" && request.Extension != "" {
		err = s.yakPushTester.TestExtensionMessage(r.Context(), request.Extension)
	} else if request.Kind == "message" {
		test := s.yakPushTester.TestMessage
		if s.store != nil {
			policy, readErr := s.store.YakSMSReplayPolicy(r.Context())
			if readErr != nil {
				s.writeStoreError(w, readErr)
				return
			}
			if policy.PreviewBody {
				test = s.yakPushTester.TestPreview
			}
		}
		err = test(r.Context())
	} else if request.Extension != "" {
		tester, ok := s.yakPushTester.(interface {
			TestExtension(context.Context, string) error
		})
		if !ok {
			err = sipbridge.ErrTestCallUnavailable
		} else {
			err = tester.TestExtension(r.Context(), request.Extension)
		}
	} else {
		err = s.yakPushTester.TestCall(r.Context())
	}
	if err != nil {
		if errors.Is(err, endpoint.ErrMessageOffline) {
			writeError(w, http.StatusConflict, "yak_message_offline", "register the selected SIP account over TLS before testing")
			return
		}
		if errors.Is(err, sipbridge.ErrTestCallBusy) {
			writeError(w, http.StatusConflict, "yak_test_busy", "the SIP extension is handling another call")
			return
		}
		if errors.Is(err, sipbridge.ErrTestCallUnavailable) {
			writeError(w, http.StatusConflict, "yak_push_not_ready", "the SIP test call is not ready")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeError(w, http.StatusGatewayTimeout, "yak_test_timeout", "the YakPhone test timed out")
			return
		}
		writeError(w, http.StatusBadGateway, "yak_test_failed", "the YakPhone test did not complete")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"kind": request.Kind, "success": true}})
}

func (s *Server) requireYakPushSession(w http.ResponseWriter, r *http.Request) bool {
	if _, bearer := bearerPrincipalFromRequest(r); bearer {
		writeError(w, http.StatusForbidden, "browser_session_required", "sign in through the VoCat web app to manage YakPhone push")
		return false
	}
	if s.yakPushSettings == nil {
		writeError(w, http.StatusServiceUnavailable, "yak_push_unavailable", "the local YakPhone push service is unavailable")
		return false
	}
	if !yakPushSecureRequest(r, s.yakPushSettings.HTTPSProxyIP()) {
		writeError(w, http.StatusForbidden, "https_required", "open VoCat over HTTPS to manage YakPhone push")
		return false
	}
	return true
}

func yakPushSecureRequest(r *http.Request, proxyIP netip.Addr) bool {
	if r.TLS != nil {
		return true
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return proxyIP.IsValid() && err == nil && peer.Addr().Unmap() == proxyIP.Unmap() &&
		r.Header.Get("X-Forwarded-Proto") == "https"
}
