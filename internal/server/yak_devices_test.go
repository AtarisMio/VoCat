package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"vocat/internal/auth"
	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/store"
)

const (
	yakDevicesURL     = "https://vocat.test/api/settings/yak-push/devices"
	yakCallbackOrigin = "https://push.example.test:8443"
)

func yakTabletExport() string {
	return strings.NewReplacer(yakTestToken, "bb"+strings.Repeat("ab", 31), yakTestAlert, "dd"+strings.Repeat("cd", 31)).Replace(yakSettingsTestExport())
}

func setupYakReceivers(t *testing.T, s *Server, origin string) {
	t.Helper()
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
	if err := settings.EnableReceivers(origin); err != nil {
		t.Fatal(err)
	}
	revision := settings.SMSRevision()
	status, _ := json.Marshal(map[string]string{"state": "ready", "revision": revision})
	if err := os.WriteFile(filepath.Join(dir, "status.json"), status, 0600); err != nil {
		t.Fatal(err)
	}
	s.yakPushSettings = settings
	t.Cleanup(func() {
		if settings.SMSRevision() != revision || settings.View().State != "ready" {
			t.Error("receiver changes invalidated the shared SIP backlog or relay status")
		}
	})
}

func TestYakDevicesSessionAndLifecycle(t *testing.T) {
	s := newSettingsAPITest(t).server
	setupYakReceivers(t, s, yakCallbackOrigin)
	service, err := auth.New(s.store, auth.Options{SessionTTL: time.Hour, BcryptCost: bcrypt.MinCost})
	if err != nil {
		t.Fatal(err)
	}
	s.auth = service
	if err := service.EnsureAdmin(t.Context(), "admin", "test-password"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Login(t.Context(), "admin", "test-password", true)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := service.CreateAPIToken(t.Context(), "writer", false, 0)
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, mode, body string, want int, code string) yakpush.ReceiversView {
		t.Helper()
		url := yakDevicesURL
		if mode == "http" {
			url = strings.Replace(url, "https:", "http:", 1)
		}
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		switch mode {
		case "anonymous":
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+writer.Token)
		default:
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session.SessionToken})
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: session.CSRFToken})
			if mode != "missing-csrf" {
				req.Header.Set(csrfHeaderName, session.CSRFToken)
			}
		}
		rec := httptest.NewRecorder()
		s.handleAPI(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d", mode, method, rec.Code, want)
		}
		if mode != "missing-csrf" && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("receiver response permits caching")
		}
		for _, secret := range []string{yakTestToken[:16], yakTestAlert[:16], yakTestSecret[:16], strings.Repeat("ab", 8), strings.Repeat("cd", 8), "callback_key", "config_json", "revision", "primary_source", `"tag"`} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("receiver response leaked internal data")
			}
		}
		var response struct {
			Data  yakpush.ReceiversView `json:"data"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Error.Code != code {
			t.Fatalf("invalid %s response, expected error code %q", method, code)
		}
		issue := want == 200 && method == "POST" && (strings.Contains(body, `"copy"`) || strings.Contains(body, `"rotate"`))
		if !issue && (strings.Contains(rec.Body.String(), "callback_url") || strings.Contains(rec.Body.String(), "/yak/token/")) {
			t.Fatal("receiver response exposed an unsolicited capability")
		}
		return response.Data
	}
	for _, method := range []string{"GET", "POST", "PUT"} {
		body := `{"id":"primary","action":"copy"}`
		request(method, "anonymous", body, 401, "unauthorized")
		request(method, "bearer", body, 403, "browser_session_required")
		request(method, "http", body, 403, "https_required")
		if method != "GET" {
			request(method, "missing-csrf", body, 403, "invalid_csrf")
		}
	}
	request("DELETE", "session", "", 405, "method_not_allowed")
	get := func() yakpush.ReceiversView { return request("GET", "session", "", 200, "") }
	view := get()
	if !view.CallbackAvailable || len(view.Devices) != 1 || view.Devices[0].ID != "primary" || view.Devices[0].CallbackEnabled {
		t.Fatal("expected a single migrated receiver with no callback issued")
	}
	if c := view.Devices[0].MaskedConfig; c.Token != "••••••••0033" || c.AlertToken != "••••••••1122" || c.PushSecret != "••••••••" {
		t.Fatal("incorrect primary masking")
	}

	put := func(id, exts, config string, status int, code string) yakpush.ReceiversView {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"name":"平板","extensions":%s,"calls_enabled":false,"sms_enabled":true,"preview_body":false,"config_json":%q}`, id, exts, config)
		return request("PUT", "session", body, status, code)
	}
	for _, exts := range []string{`null`, `[""]`, `["1001","1001"]`, `["abc"]`, `["12345678901234567"]`} {
		put("primary", exts, "", 400, "invalid_yak_device")
	}
	put("primary", "[]", yakTabletExport(), 400, "invalid_yak_device")
	put("", "[]", "", 400, "invalid_yak_device")
	put("", "[]", yakSettingsTestExport(), 409, "duplicate_yak_device")
	put("", `["1002"]`, yakTabletExport(), 200, "")
	put("", "[]", yakTabletExport(), 409, "duplicate_yak_device")
	view = get()
	if len(view.Devices) != 2 {
		t.Fatal("incorrect receiver count after save")
	}
	tablet := view.Devices[1]
	if tablet.ID == "" || tablet.ID == "primary" || tablet.Name != "平板" || tablet.CallsEnabled || !tablet.SMSEnabled || tablet.PreviewBody || !slices.Equal(tablet.Extensions, []string{"1002"}) || tablet.MaskedConfig.Token != "••••••••abab" || tablet.MaskedConfig.AlertToken != "••••••••cdcd" {
		t.Fatal("receiver preferences or masked config failed round trip")
	}
	action := func(id, action string, status int, code string) yakpush.ReceiversView {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"action":%q}`, id, action)
		return request("POST", "session", body, status, code)
	}
	copyURL := func(id string) string {
		t.Helper()
		url := action(id, "copy", 200, "").CallbackURL
		if !strings.HasPrefix(url, yakCallbackOrigin+"/yak/token/"+id+"/") {
			t.Fatal("callback was not scoped to the enrolled receiver")
		}
		return url
	}
	first := copyURL(tablet.ID)
	primary := copyURL("primary")
	put(tablet.ID, `["1001","1002"]`, "", 200, "")
	if !get().Devices[1].CallbackEnabled || copyURL(tablet.ID) != first {
		t.Fatal("copy or subscription edit unexpectedly rotated a callback")
	}
	next := action(tablet.ID, "rotate", 200, "").CallbackURL
	if next == first || copyURL(tablet.ID) != next {
		t.Fatal("rotation failed to replace callback")
	}
	action(tablet.ID, "revoke", 200, "")
	if get().Devices[1].CallbackEnabled || copyURL(tablet.ID) == next {
		t.Fatal("revoked callback was reused")
	}
	action("primary", "remove", 400, "invalid_yak_device")
	action(tablet.ID, "remove", 200, "")
	action(tablet.ID, "copy", 404, "yak_device_not_found")
	if len(get().Devices) != 1 || copyURL("primary") != primary {
		t.Fatal("removal changed the primary receiver")
	}
}

func TestYakDevicesWithoutPublicOrigin(t *testing.T) {
	f := newSettingsAPITest(t)
	setupYakReceivers(t, f.server, "")
	rec := f.request(t, "POST", yakDevicesURL, `{"id":"primary","action":"copy"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "yak_callback_unavailable") {
		t.Fatal("expected no callback when public origin is missing")
	}
}

// Use the actual queue and saved subscription snapshot. No APNs client or
// external SIP connection is involved in these attempts.
type yakTargetProbe struct {
	*yakSMSProbe
	failTag  string
	attempts [][4]string
}

func (p *yakTargetProbe) TargetSMS(_ context.Context, route sipbridge.SMSRoute, target yakpush.AlertTarget, title, body string) error {
	p.attempts = append(p.attempts, [4]string{target.Tag, route.Extension, title, body})
	if target.Tag == p.failTag {
		return context.DeadlineExceeded
	}
	return nil
}

func TestYakDevicesSMSPartialRetryAndPreview(t *testing.T) {
	for _, online := range []bool{false, true} {
		t.Run(fmt.Sprintf("online=%v", online), func(t *testing.T) {
			s, probe := newYakSMSFixture(t)
			setupYakReceivers(t, s, yakCallbackOrigin)
			options := yakpush.ReceiverOptions{Name: "Tablet", SMSEnabled: true, PreviewBody: false, Extensions: []string{"1002"}}
			if _, err := s.yakPushSettings.UpdateReceiver(options, yakTabletExport()); err != nil {
				t.Fatal(err)
			}
			targets, multi, err := s.yakPushSettings.AlertTargets("1002")
			if err != nil || !multi || len(targets) != 2 || !targets[0].Preview || targets[1].Preview || targets[0].Tag == targets[1].Tag {
				t.Fatal("incorrect subscription snapshot")
			}
			phone, tablet := targets[0].Tag, targets[1].Tag
			p := &yakTargetProbe{yakSMSProbe: probe, failTag: phone}
			p.online["b"] = online
			policy := store.DefaultYakSMSReplayPolicy()
			policy.PreviewBody = true
			saveReplayPolicy(t, s, policy)
			d := newYakSMSDispatcher(s, p)
			id := saveReplaySMS(t, s, "b", "preview")
			if err := d.tick(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("missing partial failure: %v", err)
			}
			expected := [][4]string{{phone, "1002", "b · Example", "preview"}, {tablet, "1002", "", ""}}
			if !slices.Equal(p.attempts, expected) || (len(p.delivered) > 0) != online {
				t.Fatal("one failure blocked the other receiver, disclosed a preview, or affected SIP")
			}
			refs, err := s.store.PendingYakSMS(t.Context())
			pending, _ := json.Marshal(targets[:1])
			if err != nil || len(refs) != 1 || refs[0].ID != id || refs[0].Alerted || refs[0].AlertTargets != string(pending) {
				t.Fatal("queue must retain only the failed target tag and preview flag")
			}

			// Restart after the partial failure. Opting out of previews must
			// also apply to the unsent recipient of the pending message.
			policy.PreviewBody = false
			saveReplayPolicy(t, s, policy)
			p.failTag = ""
			d = newYakSMSDispatcher(s, p)
			d.cursor = id
			replayTick(t, d)
			p.online["b"] = true
			replayTick(t, d)
			replayTick(t, d)
			expected = append(expected, [4]string{phone, "1002", "", ""})
			if !slices.Equal(p.attempts, expected) || !slices.Equal(p.delivered, [][3]string{{"1002", "Example", "preview"}}) {
				t.Fatal("restart disclosed a disabled preview, repeated a push or lost the single SIP message")
			}
			if n, err := s.store.YakSMSPendingCount(t.Context()); err != nil || n != 0 {
				t.Fatal("fully delivered message remained queued")
			}
			saveReplaySMS(t, s, "a", "other extension")
			replayTick(t, d)
			expected = append(expected, [4]string{phone, "1001", "", ""})
			if !slices.Equal(p.attempts, expected) || p.alerts != 0 || len(p.previews) != 0 || len(p.delivered) != 2 || p.delivered[1][0] != "1001" {
				t.Fatal("notification crossed extension subscriptions or fell back to a shared push")
			}
		})
	}
}
