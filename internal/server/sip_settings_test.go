package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"

	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/yakpush"
)

func (s *sipSettingsStub) ApplyDevice(revision string, account sipbridge.ExtensionUpdate) (sipbridge.SettingsView, error) {
	if revision != "v1" || account.DeviceID == "" || account.Extension == "" {
		return sipbridge.SettingsView{}, sipbridge.ErrSIPInvalid
	}
	return s.view, nil
}

type sipSettingsStub struct {
	view    sipbridge.SettingsView
	updates []sipbridge.SettingsUpdate
	err     error
}

func (s *sipSettingsStub) View() sipbridge.SettingsView { return s.view }

func (s *sipSettingsStub) PrepareDeviceChange(string) bool { return true }

func (s *sipSettingsStub) Setup(_ sipbridge.SetupRequest) (sipbridge.SettingsView, error) {
	return s.view, s.err
}

func (s *sipSettingsStub) ApplyCertificate(_ sipbridge.CertificateUpdate) (sipbridge.SettingsView, error) {
	return s.view, s.err
}

func (s *sipSettingsStub) IssueClientCertificate(_, _ string) ([]byte, string, error) {
	return []byte("encrypted"), "client.p12", s.err
}

func (s *sipSettingsStub) Apply(update sipbridge.SettingsUpdate) (sipbridge.SettingsView, error) {
	s.updates = append(s.updates, update)
	return s.view, s.err
}

const sipSettingsJSON = `{"revision":"v1","enabled":true,"port":5061,"extension":"6001","transport":"tls","srtp":true,"mtls":true}`

func TestSIPSettingsBrowserSessionAndHTTPS(t *testing.T) {
	app, service, _ := newBearerTestApplication(t)
	server := app.server.Config.Handler.(*Server)
	var logs bytes.Buffer
	server.logger = slog.New(slog.NewTextHandler(&logs, nil))
	stub := &sipSettingsStub{view: sipbridge.SettingsView{
		Configured: true, PasswordSet: true, Revision: "v2", Extension: "6001", Port: 5061,
		Enabled: true, Transport: "tls", SRTP: true, MTLS: true,
	}}
	server.sipSettings = stub
	ctx := context.Background()
	cookies, err := service.Login(ctx, "admin", "correct-password", true)
	if err != nil {
		t.Fatal(err)
	}
	apiToken, err := service.CreateAPIToken(ctx, "writer", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	password := strings.Repeat("a", 20)
	payload := strings.TrimSuffix(sipSettingsJSON, "}") + fmt.Sprintf(`,"password":%q}`, password)
	request := func(method, url string) *http.Request {
		r := httptest.NewRequest(method, url, strings.NewReader(payload))
		r.RemoteAddr = "127.0.0.1:34567"
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookies.SessionToken})
		r.AddCookie(&http.Cookie{Name: csrfCookieName, Value: cookies.CSRFToken})
		r.Header.Set(csrfHeaderName, cookies.CSRFToken)
		return r
	}
	check := func(r *http.Request, status int, expected string) {
		t.Helper()
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		if rec.Code != status || !strings.Contains(rec.Body.String(), expected) {
			t.Fatalf("got status %d, want %d with %q", rec.Code, status, expected)
		}
		if strings.Contains(rec.Body.String(), password) || strings.Contains(rec.Body.String(), `"password":`) ||
			strings.Contains(rec.Body.String(), "digest_ha1") || strings.Contains(logs.String(), password) {
			t.Fatal("SIP credentials appeared in a response or log")
		}
	}

	const url = "https://vocat.test/api/settings/sip"
	anonymous := request(http.MethodGet, url)
	anonymous.Header.Del("Cookie")
	check(anonymous, http.StatusUnauthorized, "unauthorized")
	check(request(http.MethodGet, url), http.StatusOK, `"password_set":true`)
	missingCSRF := request(http.MethodPut, url)
	missingCSRF.Header.Del(csrfHeaderName)
	check(missingCSRF, http.StatusForbidden, "invalid_csrf")
	bearer := request(http.MethodPut, url)
	bearer.Header.Set("Authorization", "Bearer "+apiToken.Token)
	check(bearer, http.StatusForbidden, "browser_session_required")
	check(request(http.MethodPut, "http://vocat.test/api/settings/sip"), http.StatusForbidden, "https_required")
	for path, method := range map[string]string{"/device": http.MethodPut, "/setup": http.MethodPost, "/certificates": http.MethodPut, "/client-certificate": http.MethodPost} {
		token := request(method, url+path)
		token.Header.Set("Authorization", "Bearer "+apiToken.Token)
		check(token, http.StatusForbidden, "browser_session_required")
		insecure := request(method, "http://vocat.test/api/settings/sip"+path)
		insecure.Header.Set("X-Forwarded-Proto", "https")
		check(insecure, http.StatusForbidden, "https_required")
		csrf := request(method, url+path)
		csrf.Header.Del(csrfHeaderName)
		check(csrf, http.StatusForbidden, "invalid_csrf")
	}

	oldPayload := payload
	payload = fmt.Sprintf(`{"revision":"v1","device_id":"cell-a","extension":"6002","password":%q,"enabled":true,"outbound_enabled":true}`, password)
	check(request(http.MethodPut, url+"/device"), http.StatusOK, `"revision":"v2"`)
	payload = oldPayload
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	server.yakPushSettings, err = yakpush.OpenSettings(directory, netip.MustParseAddr("192.168.50.1"))
	if err != nil {
		t.Fatal(err)
	}
	proxied := request(http.MethodPut, "http://vocat.test/api/settings/sip")
	proxied.Header.Set("X-Forwarded-Proto", "https")
	proxied.RemoteAddr = "192.168.50.2:18443"
	check(proxied, http.StatusForbidden, "https_required")
	if len(stub.updates) != 0 {
		t.Fatal("settings were applied for an unauthorized request")
	}
	proxied.RemoteAddr = "192.168.50.1:18443"
	check(proxied, http.StatusOK, `"revision":"v2"`)
	check(request(http.MethodPut, url), http.StatusOK, `"revision":"v2"`)
	want := sipbridge.SettingsUpdate{
		Revision: "v1", Enabled: true, Port: 5061, Extension: "6001", Transport: "tls",
		SRTP: true, MTLS: true, Password: password,
	}
	if len(stub.updates) != 2 || !reflect.DeepEqual(stub.updates[0], want) || !reflect.DeepEqual(stub.updates[1], want) {
		t.Fatal("SIP settings were not passed to the listener as submitted")
	}
}

func TestSIPCertificateAPI(t *testing.T) {
	test := newSettingsAPITest(t)
	stub := &sipSettingsStub{view: sipbridge.SettingsView{SetupAvailable: true}}
	test.server.sipSettings = stub
	const secret = "this-is-not-for-a-response"
	check := func(method, path, body string, status int, code string) {
		t.Helper()
		rec := test.request(t, method, "https://vocat.test/api/settings/sip/"+path, body)
		if rec.Code != status || !strings.Contains(rec.Body.String(), code) || strings.Contains(rec.Body.String(), secret) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected %s status %d, expected safe %d response with %q", path, rec.Code, status, code)
		}
	}
	check("POST", "setup", `{"password":"`+secret+`"}`, 200, "setup_available")
	stub.view.Configured = true
	upload := `{"revision":"v1","kind":"server","certificate_pem":"public","key_pem":"` + secret + `"}`
	issue := `{"revision":"v1","password":"` + secret + `"}`
	check("PUT", "certificates", upload, 200, "configured")
	check("POST", "client-certificate", issue, 200, `"pkcs12":"ZW5jcnlwdGVk"`)
	check("GET", "client-certificate", "", 405, "method")
	check("POST", "client-certificate", `{"revision":"v1","password":"password","extension":"6002"}`, 400, "sip_invalid")
	check("PUT", "certificates", `{"revision":"v1","kind":"server","key_file":"/tmp/key"}`, 400, "sip_invalid")
	stub.err = fmt.Errorf("%s: %w", secret, sipbridge.ErrSIPIssuerUnavailable)
	check("POST", "client-certificate", issue, 409, "sip_issuer_unavailable")
	stub.err = fmt.Errorf("%s: %w", secret, sipbridge.ErrSIPIssueFailed)
	check("POST", "client-certificate", issue, 500, "sip_issue_failed")
	stub.err = fmt.Errorf("%s: %w", secret, sipbridge.ErrSIPTLSInvalid)
	check("PUT", "certificates", upload, 400, "sip_tls_invalid")
}

func TestSIPSettingsValidateBodyAndSanitizeErrors(t *testing.T) {
	test := newSettingsAPITest(t)
	const url = "https://vocat.test/api/settings/sip"
	check := func(method, payload string, status int, expected string) {
		t.Helper()
		rec := test.request(t, method, url, payload)
		if rec.Code != status || !strings.Contains(rec.Body.String(), expected) ||
			strings.Contains(rec.Body.String(), "internal details") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("got status %d, want %d with safe %q response", rec.Code, status, expected)
		}
	}
	check(http.MethodGet, "", http.StatusOK, `"configured":false`)
	check(http.MethodPut, sipSettingsJSON, http.StatusServiceUnavailable, "sip_unavailable")
	stub := &sipSettingsStub{view: sipbridge.SettingsView{Configured: true}}
	test.server.sipSettings = stub
	for _, badBody := range []string{
		"null", "{}",
		strings.Replace(sipSettingsJSON, `"enabled":true,`, "", 1),
		strings.Replace(sipSettingsJSON, `"srtp":true,`, "", 1),
		strings.Replace(sipSettingsJSON, `"mtls":true`, `"mtls":null`, 1),
		strings.Replace(sipSettingsJSON, `"revision":"v1",`, "", 1),
		strings.Replace(sipSettingsJSON, "5061", "65536", 1),
		strings.Replace(sipSettingsJSON, `"mtls":true`, `"mtls":true,"listen_ip":"internal details"`, 1),
	} {
		check(http.MethodPut, badBody, http.StatusBadRequest, "sip_invalid")
	}
	if len(stub.updates) != 0 {
		t.Fatal("malformed requests reached the listener")
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{sipbridge.ErrSIPInvalid, http.StatusBadRequest, "sip_invalid"},
		{sipbridge.ErrSIPPasswordRequired, http.StatusBadRequest, "sip_password_required"},
		{sipbridge.ErrSIPBusy, http.StatusConflict, "sip_busy"},
		{sipbridge.ErrSIPPortUnavailable, http.StatusConflict, "sip_port_unavailable"},
		{sipbridge.ErrSIPTLSInvalid, http.StatusBadRequest, "sip_tls_invalid"},
		{sipbridge.ErrSIPRevisionConflict, http.StatusConflict, "sip_revision_conflict"},
		{errors.New("database failure"), http.StatusInternalServerError, "sip_save_failed"},
	} {
		stub.err = fmt.Errorf("internal details: %w", tc.err)
		check(http.MethodPut, sipSettingsJSON, tc.status, tc.code)
	}
}
