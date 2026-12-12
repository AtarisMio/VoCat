package sipbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"vocat/internal/sipbridge/yakpush"
)

func TestManagedSMSWaitsForCurrentRelaySettings(t *testing.T) {
	var requests atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(relay.Close)
	client, err := yakpush.NewSelfHosted(relay.URL, "isolated-smoke-test-key-not-for-production")
	if err != nil {
		t.Fatal(err)
	}
	settings, config, acknowledge := managedSMSSettings(t)
	bridge := &Bridge{push: client, pushSettings: settings}
	notify := func(ctx context.Context, want int32) {
		t.Helper()
		if err := bridge.AlertSMS(ctx); err != nil && err != ErrSMSNotReady {
			t.Fatal(err)
		}
		if got := requests.Load(); got != want {
			t.Fatalf("sent %d requests, want %d", got, want)
		}
	}

	notify(t.Context(), 0)
	if _, err := settings.Save(config, false, true); err != nil {
		t.Fatal(err)
	}
	notify(t.Context(), 0)
	oldRevision := acknowledge()
	notify(t.Context(), 1)
	newConfig := strings.Replace(config, strings.Repeat("0102", 16), strings.Repeat("0103", 16), 1)
	if _, err := settings.Save(newConfig, false, true); err != nil {
		t.Fatal(err)
	}
	newRevision := acknowledge()
	notify(yakpush.ContextWithSMSRevision(t.Context(), oldRevision), 1)
	notify(yakpush.ContextWithSMSRevision(t.Context(), newRevision), 2)
	if _, err := settings.Save("", false, false); err != nil {
		t.Fatal(err)
	}
	notify(t.Context(), 2)

	bridge.pushSettings = nil
	notify(t.Context(), 3)
}

func managedSMSSettings(t *testing.T) (*yakpush.Settings, string, func() string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := yakpush.OpenSettings(directory, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]string{
		"environment": "production",
		"token":       strings.Repeat("0102", 16),
		"alert_token": strings.Repeat("0304", 16),
		"push_secret": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("AB", 16))),
	})
	if err != nil {
		t.Fatal(err)
	}
	acknowledge := func() string {
		t.Helper()
		stored, err := os.ReadFile(filepath.Join(directory, "device.json"))
		if err != nil {
			t.Fatal(err)
		}
		var saved struct{ Revision string }
		if err := json.Unmarshal(stored, &saved); err != nil {
			t.Fatal(err)
		}
		status, err := json.Marshal(map[string]string{"revision": saved.Revision, "state": "ready"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "status.json"), status, 0600); err != nil {
			t.Fatal(err)
		}
		return saved.Revision
	}
	return settings, string(config), acknowledge
}

func TestManagedPreviewPinsPhoneAndTestsOnlyFixedText(t *testing.T) {
	_, b, u := accountsFixture(t)
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	b.listener.service.Close()
	b.listener.current.Transport = "tls"
	settings, config, acknowledge := managedSMSSettings(t)
	b.pushSettings = settings
	var requests atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if r.URL.Path != "/v1/alert" || json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 2 ||
			payload["title"] != "VoCat · 短信预览测试" || payload["body"] != "这是一条测试短信，仅用于检查锁屏预览。" {
			t.Error("unexpected preview route or content")
		}
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(relay.Close)
	client, err := yakpush.NewSelfHosted(relay.URL, "isolated-smoke-test-key-not-for-production")
	if err != nil {
		t.Fatal(err)
	}
	b.push = client
	ctx := t.Context()
	if _, err := settings.Save(config, false, true); err != nil {
		t.Fatal(err)
	}
	if b.TestPreview(ctx) != ErrSMSNotReady {
		t.Fatal("sent while relay was unavailable")
	}
	route := b.SMSRoute("cell-a", acknowledge())
	if err := b.TestPreview(ctx); err != nil {
		t.Fatal(err)
	}
	replacement := strings.Replace(config, strings.Repeat("0304", 16), strings.Repeat("0305", 16), 1)
	if _, err := settings.Save(replacement, false, true); err != nil {
		t.Fatal(err)
	}
	acknowledge()
	if b.PreviewSMS(ctx, route, "Title", "Body") != ErrSMSNotReady {
		t.Fatal("queued preview would reach replacement phone")
	}
	if _, err := settings.Save("", false, false); err != nil {
		t.Fatal(err)
	}
	acknowledge()
	if b.TestPreview(ctx) != ErrSMSNotReady || requests.Load() != 1 {
		t.Fatal("disabled or stale preview submitted")
	}
}
