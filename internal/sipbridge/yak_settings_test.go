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
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := yakpush.OpenSettings(directory, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	bridge := &Bridge{push: client, pushHost: "localhost", pushSettings: settings}
	notify := func(ctx context.Context, want int32) {
		t.Helper()
		if err := bridge.NotifySMS(ctx, "VoCat", "test"); err != nil {
			t.Fatal(err)
		}
		if got := requests.Load(); got != want {
			t.Fatalf("sent %d requests, want %d", got, want)
		}
	}

	notify(t.Context(), 0)
	config, err := json.Marshal(map[string]string{
		"environment": "production",
		"token":       strings.Repeat("0102", 16),
		"alert_token": strings.Repeat("0304", 16),
		"push_secret": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("AB", 16))),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.Save(string(config), false, true); err != nil {
		t.Fatal(err)
	}
	notify(t.Context(), 0)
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
	oldRevision := acknowledge()
	notify(t.Context(), 1)
	newConfig := strings.Replace(string(config), strings.Repeat("0102", 16), strings.Repeat("0103", 16), 1)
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
