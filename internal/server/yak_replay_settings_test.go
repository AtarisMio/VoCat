package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vocat/internal/auth"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/store"
)

const (
	replayURL    = "https://vocat.test/api/settings/yak-push/replay"
	replayUpdate = `{"auto_replay":false,"retention_days":90,"per_device_limit":2000,"poll_seconds":300,"batch_size":50,"retry_unconfirmed":true}`
)

func newYakReplayTest(t *testing.T) *Server {
	t.Helper()
	s := newSettingsAPITest(t).server
	s.yakSMSReplayWake = make(chan struct{}, 1)
	if err := s.store.EnsureYakSMSQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := yakpush.OpenSettings(dir, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.Save(yakSettingsTestExport(), true, true); err != nil {
		t.Fatal(err)
	}
	s.yakPushSettings = settings
	revision := settings.SMSRevision()
	file := filepath.Join(dir, "device.json")
	before, err := os.Stat(file)
	if err != nil || revision == "" {
		t.Fatal("missing test push settings")
	}
	t.Cleanup(func() {
		after, err := os.Stat(file)
		if err != nil || !os.SameFile(before, after) || settings.SMSRevision() != revision {
			t.Error("replay settings rewrote the push device or changed its revision")
		}
	})
	return s
}

func requestYakReplay(t *testing.T, s *Server, req *http.Request, want int, code string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	if !s.routeSettingsAPI(rec, req, "settings/yak-push/replay") {
		t.Fatal("missing Yak replay settings route")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("response permits caching")
	}
	for _, secret := range []string{yakTestToken[:12], yakTestAlert[:12], yakTestSecret[:12], "private-sms", "private-device", "push_secret", "revision"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatal("replay response leaked private data")
		}
	}
	if rec.Code != want {
		t.Fatalf("%s returned %d, want %d", req.Method, rec.Code, want)
	}
	wokeReplay := false
	select {
	case <-s.yakSMSReplayWake:
		wokeReplay = true
	default:
	}
	if wokeReplay != (want == http.StatusOK && req.Method == http.MethodPut) {
		t.Fatal("only a successful policy save should wake replay")
	}
	if code != "" {
		var response errorEnvelope
		if json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Error.Code != code {
			t.Fatalf("expected error %q", code)
		}
	}
	return rec
}

func TestYakReplaySettingsRoundTrip(t *testing.T) {
	s := newYakReplayTest(t)
	check := func(method, body string, want map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, replayURL, strings.NewReader(body))
		resp := requestYakReplay(t, s, req, 200, "")
		data, ok := decodeSettingsResponse(t, resp)["data"].(map[string]any)
		if !ok || !maps.Equal(data, want) {
			t.Fatal("replay response does not match the settings and current pending count")
		}
	}
	check("GET", "", map[string]any{
		"auto_replay": true, "retention_days": 7.0, "per_device_limit": 200.0,
		"poll_seconds": 2.0, "batch_size": 8.0, "retry_unconfirmed": false, "pending_count": 0.0, "preview_body": false,
	})
	msg, err := s.store.SaveSMSMessage(t.Context(), store.SMSMessage{
		DeviceID: "private-device", Direction: "inbound", Peer: "12345", Body: "private-sms",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.QueueYakSMS(t.Context(), store.YakSMSRef{
		ID: msg.ID, DeviceID: msg.DeviceID, Extension: "6002", Revision: s.yakPushSettings.SMSRevision(),
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"auto_replay": false, "retention_days": 90.0, "per_device_limit": 2000.0,
		"poll_seconds": 300.0, "batch_size": 50.0, "retry_unconfirmed": true, "pending_count": 1.0, "preview_body": false,
	}
	check("PUT", replayUpdate, want)
	want["preview_body"] = true
	check("PUT", `{"preview_body":true,`+replayUpdate[1:], want)
	check("GET", "", want)
	check("PUT", replayUpdate, want)
	want["preview_body"] = false
	check("PUT", `{"preview_body":false,`+replayUpdate[1:], want)
	check("GET", "", want)
}

func TestYakReplaySettingsRejectPartialOrUnsafeWrites(t *testing.T) {
	s := newYakReplayTest(t)
	reject := func(body string) {
		t.Helper()
		req := httptest.NewRequest("PUT", replayURL, strings.NewReader(body))
		requestYakReplay(t, s, req, 400, "invalid_yak_replay_settings")
	}
	for _, body := range []string{"", "null", "[]", "{}", replayUpdate + "{}",
		strings.Replace(replayUpdate, "auto_replay", "AUTO_REPLAY", 1),
		`{"auto_replay":true,` + replayUpdate[1:],
		`{"pending_count":1,` + replayUpdate[1:],
		`{"preview_body":null,` + replayUpdate[1:],
		`{"preview_body":true,"preview_body":false,` + replayUpdate[1:],
		`{"preview_body":"true",` + replayUpdate[1:],
		`{"preview_after_id":0,` + replayUpdate[1:],
		`{"push_secret":"private-sms",` + replayUpdate[1:],
	} {
		reject(body)
	}
	parts := strings.Split(strings.Trim(replayUpdate, "{}"), ",")
	for i, field := range parts {
		name, _, _ := strings.Cut(field, ":")
		without := slices.Delete(slices.Clone(parts), i, i+1)
		reject("{" + strings.Join(without, ",") + "}")
		for _, invalid := range []string{"null", "0", "3000", `"1"`} {
			reject(strings.Replace(replayUpdate, field, name+":"+invalid, 1))
		}
	}
	got := requestYakReplay(t, s, httptest.NewRequest("GET", replayURL, nil), 200, "")
	if decodeSettingsResponse(t, got)["data"].(map[string]any)["auto_replay"] != true {
		t.Fatal("invalid PUT modified the stored replay policy")
	}
}

func TestYakReplaySettingsRequireSessionAndStorage(t *testing.T) {
	s := newYakReplayTest(t)
	for _, method := range []string{"GET", "PUT"} {
		anonymous := httptest.NewRecorder()
		s.handleAPI(anonymous, httptest.NewRequest(method, replayURL, strings.NewReader(replayUpdate)))
		if anonymous.Code != http.StatusUnauthorized || anonymous.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("anonymous %s returned %d", method, anonymous.Code)
		}
		insecure := httptest.NewRequest(method, strings.Replace(replayURL, "https:", "http:", 1), strings.NewReader(replayUpdate))
		insecure.Header.Set("X-Forwarded-Proto", "https")
		requestYakReplay(t, s, insecure, 403, "https_required")
		req := httptest.NewRequest(method, replayURL, strings.NewReader(replayUpdate))
		ctx := context.WithValue(req.Context(), apiTokenContextKey{}, auth.APITokenPrincipal{})
		requestYakReplay(t, s, req.WithContext(ctx), 403, "browser_session_required")
	}
	if out := requestYakReplay(t, s, httptest.NewRequest("POST", replayURL, nil), 405, "method_not_allowed"); out.Header().Get("Allow") != "GET, PUT" {
		t.Fatal("missing allowed methods")
	}
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "PUT"} {
		requestYakReplay(t, s, httptest.NewRequest(method, replayURL, strings.NewReader(replayUpdate)), 500, "database_error")
	}
	s.store = nil
	requestYakReplay(t, s, httptest.NewRequest("GET", replayURL, nil), 503, "yak_replay_unavailable")
	s.yakPushSettings = nil
	requestYakReplay(t, s, httptest.NewRequest("GET", replayURL, nil), 503, "yak_push_unavailable")
}
