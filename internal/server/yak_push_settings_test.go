package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/store"
)

var (
	yakTestToken  = strings.Repeat("0a", 30) + "0033"
	yakTestAlert  = strings.Repeat("0b", 30) + "1122"
	yakTestSecret = base64.StdEncoding.EncodeToString([]byte("Test fixture. Never a secret key"))
)

func yakSettingsTestExport() string {
	return fmt.Sprintf(`{"environment":"production","token":%q,"alert_token":%q,"push_secret":%q}`, yakTestToken, yakTestAlert, yakTestSecret)
}

func TestYakPushSettingsSaveKeepsDevicePrivateAndGatesByRevision(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := yakpush.OpenSettings(directory, netip.MustParseAddr("192.168.50.1"))
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{yakPushSettings: settings, maxRequestBodyBytes: 1 << 20}
	credentials := yakSettingsTestExport()
	request := func(method, source, export string, calls, sms bool) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]any{"config_json": export, "calls_enabled": calls, "sms_enabled": sms})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "/api/settings/yak-push", strings.NewReader(string(body)))
		req.RemoteAddr = source
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		if !server.routeSettingsAPI(rec, req, "settings/yak-push") {
			t.Fatal("settings route is missing")
		}
		if strings.Contains(rec.Body.String(), yakTestToken[:12]) || strings.Contains(rec.Body.String(), yakTestAlert[:12]) || strings.Contains(rec.Body.String(), yakTestSecret[:12]) {
			t.Fatal("response exposed a credential")
		}
		return rec
	}
	proxy := "192.168.50.1:41230"
	if got := request(http.MethodPut, "192.168.50.40:41230", credentials, true, true); got.Code != http.StatusForbidden {
		t.Fatal("an untrusted HTTP source could write settings")
	}
	if got := request(http.MethodPut, proxy, `{"token":"xxxxx"}`, true, true); got.Code != http.StatusBadRequest {
		t.Fatal("the redacted export was accepted")
	}
	if got := request(http.MethodPut, proxy, credentials, true, true); got.Code != http.StatusOK || settings.View().State != "applying" {
		t.Fatalf("save returned %d, view=%+v", got.Code, settings.View())
	}
	if info, err := os.Stat(filepath.Join(directory, "device.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("saved configuration is not private: %v", err)
	}
	acknowledge := func(revision string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"revision": revision, "state": "ready"})
		if err := os.WriteFile(filepath.Join(directory, "status.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := settings.SMSRevision()
	acknowledge(first)
	if got := request(http.MethodGet, proxy, "", false, false); !strings.Contains(got.Body.String(), `"state":"ready"`) ||
		got.Header().Get("Cache-Control") != "no-store" || !settings.AllowsCalls() {
		t.Fatal("ready configuration not returned")
	} else {
		view := decodeSettingsResponse(t, got)["data"].(map[string]any)
		export := view["masked_config"].(map[string]any)
		if export["token"] != "••••••••0033" || export["alert_token"] != "••••••••1122" || export["push_secret"] != "••••••••" ||
			export["environment"] != "production" || export["endpoint"] != "https://api.push.apple.com" || export["topic"] != "com.yakteam.phone.voip" {
			t.Fatal("incorrect masked configuration")
		}
	}
	if got := request(http.MethodPut, proxy, "", false, true); got.Code != http.StatusOK || settings.AllowsCalls() || settings.SMSRevision() == first {
		t.Fatal("updating only toggles did not invalidate the old acknowledgement")
	}
	current := settings.SMSRevision()
	acknowledge(current)
	sent := 0
	send := func() error { sent++; return nil }
	for _, revision := range []string{first, current} {
		if err := settings.WithSMS(yakpush.ContextWithSMSRevision(context.Background(), revision), send); err != nil {
			t.Fatal(err)
		}
	}
	if sent != 1 {
		t.Fatalf("expected one matching delivery, sent %d", sent)
	}
}

func TestYakPushTestRequiresReadyHTTPSAndUsesOnlyFixedTests(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := yakpush.OpenSettings(directory, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.Save(yakSettingsTestExport(), true, true); err != nil {
		t.Fatal(err)
	}
	tester := &testYakPushDispatcher{}
	server := &Server{yakPushSettings: settings, yakPushTester: tester, maxRequestBodyBytes: 1 << 20}
	post := func(scheme, body string, expect int, response string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, scheme+"://vocat.test/api/settings/yak-push/test", strings.NewReader(body))
		rec := httptest.NewRecorder()
		if !server.routeSettingsAPI(rec, req, "settings/yak-push/test") || rec.Code != expect || !strings.Contains(rec.Body.String(), response) {
			t.Fatalf("status=%d, expected %d with %q", rec.Code, expect, response)
		}
	}
	post("http", `{"kind":"call"}`, http.StatusForbidden, "https_required")
	post("https", `{"kind":"call"}`, http.StatusConflict, "yak_push_not_ready")
	post("https", `{"kind":"call","destination":"5551234"}`, http.StatusBadRequest, "invalid_yak_test")
	if tester.messages != 0 || tester.calls != 0 {
		t.Fatal("invalid requests triggered test actions")
	}
	status, _ := json.Marshal(map[string]string{"revision": settings.SMSRevision(), "state": "ready"})
	if err := os.WriteFile(filepath.Join(directory, "status.json"), status, 0600); err != nil {
		t.Fatal(err)
	}
	post("https", `{"kind":"message"}`, http.StatusOK, `"kind":"message"`)
	post("https", `{"kind":"message","extension":"1002"}`, http.StatusOK, `"kind":"message"`)
	post("https", `{"kind":"message","extension":"1002","body":"oops"}`, http.StatusBadRequest, "invalid_yak_test")
	post("https", `{"kind":"message","extension":"9999"}`, http.StatusConflict, "yak_message_offline")
	if tester.target != "1002" {
		t.Fatal("message did not target selected extension")
	}
	post("https", `{"kind":"call"}`, http.StatusOK, `"kind":"call"`)
	fixture, _ := newYakSMSFixture(t)
	server.store = fixture.store
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, server, cfg)
	post("https", `{"kind":"message","body":"oops"}`, http.StatusBadRequest, "invalid_yak_test")
	post("https", `{"kind":"message"}`, http.StatusOK, `"kind":"message"`)
	if tester.messages != 1 || tester.calls != 1 || tester.previews != 1 {
		t.Fatal("configured tests were not dispatched")
	}
}

type testYakPushDispatcher struct {
	messages, calls, previews int
	target                    string
}

func (d *testYakPushDispatcher) TestExtensionMessage(_ context.Context, ext string) error {
	if ext != "1002" {
		return endpoint.ErrMessageOffline
	}
	d.target = ext
	return nil
}

func (d *testYakPushDispatcher) TestPreview(context.Context) error { d.previews++; return nil }
func (d *testYakPushDispatcher) TestMessage(context.Context) error { d.messages++; return nil }
func (d *testYakPushDispatcher) TestCall(context.Context) error    { d.calls++; return nil }
