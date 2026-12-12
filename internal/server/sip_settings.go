package server

import (
	"errors"
	"net/http"

	"vocat/internal/sipbridge"
)

type sipSettingsController interface {
	PrepareDeviceChange(string) bool
	View() sipbridge.SettingsView
	ApplyDevice(string, sipbridge.ExtensionUpdate) (sipbridge.SettingsView, error)
	Apply(sipbridge.SettingsUpdate) (sipbridge.SettingsView, error)
	Setup(sipbridge.SetupRequest) (sipbridge.SettingsView, error)
	ApplyCertificate(sipbridge.CertificateUpdate) (sipbridge.SettingsView, error)
	IssueClientCertificate(revision, password string) ([]byte, string, error)
}

func (s *Server) handleSIPSettings(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Cache-Control", "no-store")
	// handleAPI has already checked the administrator session and CSRF
	// token for browser writes. API tokens must not manage SIP credentials.
	if _, bearer := bearerPrincipalFromRequest(r); bearer {
		writeError(w, http.StatusForbidden, "browser_session_required", "sign in through the VoCat web app to manage SIP")
		return
	}
	proxyIP := s.sipHTTPSProxyIP
	if !proxyIP.IsValid() && s.yakPushSettings != nil {
		proxyIP = s.yakPushSettings.HTTPSProxyIP()
	}
	if !yakPushSecureRequest(r, proxyIP) {
		writeError(w, http.StatusForbidden, "https_required", "open VoCat over HTTPS to manage SIP")
		return
	}
	var view sipbridge.SettingsView
	if s.sipSettings != nil {
		s.deviceConfigMu.Lock()
		view = s.sipSettings.View()
		s.deviceConfigMu.Unlock()
	}
	if path == "settings/sip" && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"data": view})
		return
	}
	method := http.MethodPut
	if path == "settings/sip/setup" || path == "settings/sip/client-certificate" {
		method = http.MethodPost
	}
	if !requireMethod(w, r, method) {
		return
	}
	if !view.Configured && !(view.SetupAvailable && path == "settings/sip/setup") {
		writeError(w, http.StatusServiceUnavailable, "sip_unavailable", "SIP is unavailable on this deployment")
		return
	}
	switch path {
	case "settings/sip/device":
		var account struct {
			Revision        string `json:"revision"`
			DeviceID        string `json:"device_id"`
			Extension       string `json:"extension"`
			Password        string `json:"password"`
			Enabled         *bool  `json:"enabled"`
			OutboundEnabled *bool  `json:"outbound_enabled"`
		}
		if err := s.decodeJSON(w, r, &account); err != nil || account.DeviceID == "" || account.Revision == "" || account.Enabled == nil || account.OutboundEnabled == nil {
			writeSIPSettingsError(w, sipbridge.ErrSIPInvalid)
			return
		}
		s.deviceConfigMu.Lock()
		result, err := s.sipSettings.ApplyDevice(account.Revision, sipbridge.ExtensionUpdate{
			DeviceID: account.DeviceID, Extension: account.Extension, Password: account.Password, Enabled: *account.Enabled, OutboundEnabled: *account.OutboundEnabled,
		})
		s.deviceConfigMu.Unlock()
		if err != nil {
			writeSIPSettingsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
		return
	case "settings/sip/setup":
		var setup sipbridge.SetupRequest
		if err := s.decodeJSON(w, r, &setup); err != nil {
			writeSIPSettingsError(w, sipbridge.ErrSIPInvalid)
			return
		}
		s.deviceConfigMu.Lock()
		result, err := s.sipSettings.Setup(setup)
		s.deviceConfigMu.Unlock()
		if err != nil {
			writeSIPSettingsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
		return
	case "settings/sip/certificates":
		var update sipbridge.CertificateUpdate
		if err := s.decodeJSON(w, r, &update); err != nil || update.Revision == "" || update.Kind == "" {
			writeSIPSettingsError(w, sipbridge.ErrSIPInvalid)
			return
		}
		result, err := s.sipSettings.ApplyCertificate(update)
		if err != nil {
			writeSIPSettingsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
		return
	case "settings/sip/client-certificate":
		var issue struct {
			Revision string `json:"revision"`
			Password string `json:"password"`
		}
		if err := s.decodeJSON(w, r, &issue); err != nil || issue.Revision == "" || issue.Password == "" {
			writeSIPSettingsError(w, sipbridge.ErrSIPInvalid)
			return
		}
		data, filename, err := s.sipSettings.IssueClientCertificate(issue.Revision, issue.Password)
		if err != nil {
			writeSIPSettingsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"filename": filename, "pkcs12": data}})
		return
	}

	// A missing or null security toggle must never silently disable it.
	var request struct {
		Revision  string `json:"revision"`
		Enabled   *bool  `json:"enabled"`
		Port      int    `json:"port"`
		Extension string `json:"extension"`
		Password  string `json:"password"`
		Transport string `json:"transport"`
		SRTP      *bool  `json:"srtp"`
		MTLS      *bool  `json:"mtls"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil || request.Revision == "" ||
		request.Port < 1 || request.Port > 65535 || request.Extension == "" || request.Transport == "" ||
		request.Enabled == nil || request.SRTP == nil || request.MTLS == nil {
		writeSIPSettingsError(w, sipbridge.ErrSIPInvalid)
		return
	}
	view, err := s.sipSettings.Apply(sipbridge.SettingsUpdate{
		Revision: request.Revision, Enabled: *request.Enabled, Port: request.Port,
		Extension: request.Extension, Password: request.Password, Transport: request.Transport,
		SRTP: *request.SRTP, MTLS: *request.MTLS,
	})
	if err != nil {
		writeSIPSettingsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": view})
}

func writeSIPSettingsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sipbridge.ErrSIPInvalid):
		writeError(w, http.StatusBadRequest, "sip_invalid", "invalid SIP settings")
	case errors.Is(err, sipbridge.ErrSIPPasswordRequired):
		writeError(w, http.StatusBadRequest, "sip_password_required", "the extension requires a new password")
	case errors.Is(err, sipbridge.ErrSIPBusy):
		writeError(w, http.StatusConflict, "sip_busy", "wait until the current call ends")
	case errors.Is(err, sipbridge.ErrSIPPortUnavailable):
		writeError(w, http.StatusConflict, "sip_port_unavailable", "the selected SIP port is unavailable")
	case errors.Is(err, sipbridge.ErrSIPTLSInvalid):
		writeError(w, http.StatusBadRequest, "sip_tls_invalid", "check the SIP TLS configuration")
	case errors.Is(err, sipbridge.ErrSIPIssuerUnavailable):
		writeError(w, http.StatusConflict, "sip_issuer_unavailable", "no matching SIP client CA signing key")
	case errors.Is(err, sipbridge.ErrSIPIssueFailed):
		writeError(w, http.StatusInternalServerError, "sip_issue_failed", "could not issue client certificate")
	case errors.Is(err, sipbridge.ErrSIPRevisionConflict):
		writeError(w, http.StatusConflict, "sip_revision_conflict", "reload SIP settings before saving")
	default:
		writeError(w, http.StatusInternalServerError, "sip_save_failed", "could not save SIP settings")
	}
}
