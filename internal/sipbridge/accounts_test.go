package sipbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/store"
)

func accountsFixture(t *testing.T) (Options, *Bridge, SettingsUpdate) {
	t.Helper()
	opt := managedOptions(t)
	for _, id := range []string{"cell-a", "cell-b"} {
		if err := opt.SettingsStore.UpsertDevice(t.Context(), store.Device{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	b := openManagedBridge(t, opt)
	u := editView(b.View())
	u.AdditionalExtensions = []ExtensionUpdate{
		{DeviceID: "cell-a", Extension: "1002", Password: rand.Text(), Enabled: true},
		{DeviceID: "cell-b", Extension: "1003", Password: rand.Text(), Enabled: true},
	}
	return opt, b, u
}

func TestAdditionalExtensionsPersistAndAreIsolated(t *testing.T) {
	opt, b, u := accountsFixture(t)
	before := b.listener.current.Verifier
	v, err := b.Apply(u)
	if err != nil || len(v.AdditionalExtensions) != 2 || !v.Running || v.Port != u.Port {
		t.Fatalf("apply extensions: %v", err)
	}
	raw, _ := json.Marshal(v)
	saved, err := opt.SettingsStore.AppSetting(t.Context(), b.listener.key)
	if err != nil || !saved.Sensitive || b.listener.current.Verifier != before {
		t.Fatal("lost primary credential or sensitive flag")
	}
	for i, x := range u.AdditionalExtensions {
		if !v.AdditionalExtensions[i].PasswordSet || bytes.Contains(raw, []byte(x.Password)) || bytes.Contains(saved.Value, []byte(x.Password)) || bytes.Contains(raw, []byte(b.listener.current.AdditionalExtensions[i].Verifier)) {
			t.Fatal("credential not protected")
		}
	}
	b.listener.service.Close()
	b = openManagedBridge(t, opt)
	for device, want := range map[string]string{"cell-a": "1002", "cell-b": "1003", "test-modem": "1001", "unknown": ""} {
		if got := b.ExtensionForDevice(device); got != want {
			t.Fatalf("route %s: got %s want %s", device, got, want)
		}
	}
	// Old administration clients must not delete the additional accounts.
	next, err := b.Apply(editView(b.View()))
	if err != nil || len(next.AdditionalExtensions) != 2 {
		t.Fatal("legacy save removed accounts")
	}
	change := editView(next)
	change.AdditionalExtensions = []ExtensionUpdate{{DeviceID: "cell-b", Extension: "1003", Enabled: false}}
	verifier := b.listener.current.AdditionalExtensions[1].Verifier
	if _, err = b.Apply(change); err != nil || len(b.listener.current.AdditionalExtensions) != 1 || b.listener.current.AdditionalExtensions[0].Verifier != verifier || b.ExtensionForDevice("cell-b") != "" || b.ExtensionForDevice("cell-a") != "" {
		t.Fatal("delete, disable or preserve failed", err)
	}
}

func TestRejectConflictingRoutesBeforeReplacingListener(t *testing.T) {
	_, b, u := accountsFixture(t)
	old := b.listener.service
	for _, row := range []ExtensionUpdate{
		{Extension: "1001", DeviceID: "cell-b", Password: rand.Text()},
		{Extension: "1002", DeviceID: "cell-b", Password: rand.Text()},
		{Extension: "1003", DeviceID: "test-modem", Password: rand.Text()},
		{Extension: "1003", DeviceID: "cell-a", Password: rand.Text()},
		{Extension: "1003", DeviceID: "absent", Password: rand.Text()},
		{Extension: "1003", DeviceID: "cell-b"},
	} {
		u.AdditionalExtensions[1] = row
		if _, err := b.Apply(u); err == nil || !b.listener.running() || b.listener.service != old {
			t.Fatal("accepted or disrupted an invalid route")
		}
	}
}

func TestSecondaryIncomingPinnedToExtension(t *testing.T) {
	_, b, u := accountsFixture(t)
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	dialed := make(chan string, 1)
	b.dial = func(ctx context.Context, ext, caller string) (phoneLeg, error) {
		dialed <- ext
		return nil, errors.New("test stop")
	}
	call := &testCellularCall{testIMS: &testIMS{state: "ringing"}, closed: make(chan struct{})}
	b.IncomingCellular("cell-b", "1", "test", call)
	select {
	case <-call.closed:
	case <-time.After(time.Second):
		t.Fatal("stalled")
	}
	select {
	case got := <-dialed:
		if got != "1003" {
			t.Fatalf("wrong extension %s", got)
		}
	default:
		t.Fatal("secondary not routed")
	}
}

func TestYakSMSIncludesSourceAndNeverFallsBack(t *testing.T) {
	_, b, u := accountsFixture(t)
	u.AdditionalExtensions[1].Enabled = false
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	messages := make(chan string, 4)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		messages <- p.Body
		w.WriteHeader(204)
	}))
	defer relay.Close()
	var err error
	b.push, err = yakpush.NewSelfHosted(relay.URL, rand.Text()+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"cell-b", "unknown", "cell-a"} {
		sent, err := b.NotifyDeviceSMS(t.Context(), device, "移动", "test", "hello")
		if err != nil || sent != (device == "cell-a") {
			t.Fatalf("unexpected SMS status on %s: %v", device, err)
		}
	}
	if len(messages) != 1 || <-messages != "[移动 · 1002] hello" {
		t.Fatal("incorrect SMS route or label")
	}
}

func TestDisabledPrimaryRemovalPreservesSharedListener(t *testing.T) {
	for _, web := range []bool{false, true} {
		name := "environment"
		if web {
			name = "web"
		}
		t.Run(name, func(t *testing.T) {
			opts := managedOptions(t)
			opts.WebSetup = web
			for _, id := range []string{opts.DeviceID, "other"} {
				if err := opts.SettingsStore.UpsertDevice(t.Context(), store.Device{ID: id, Name: id}); err != nil {
					t.Fatal(err)
				}
			}
			start := opts
			if web {
				start.DeviceID = ""
			}
			b := openManagedBridge(t, start)
			if web {
				v, err := b.Setup(SetupRequest{DeviceID: opts.DeviceID, ListenIP: "127.0.0.1", LAN: "127.0.0.1/32", Port: int(opts.Endpoint.Listen.Port()), Extension: "1001", Password: rand.Text()})
				if err != nil {
					t.Fatal(err)
				}
				u := editView(v)
				u.Transport, u.Enabled, u.MTLS, u.SRTP = "udp", true, false, false
				if _, err := b.Apply(u); err != nil {
					t.Fatal(err)
				}
			}
			v, err := b.ApplyDevice(b.View().Revision, ExtensionUpdate{DeviceID: "other", Enabled: true, Extension: "1002", Password: rand.Text()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = b.ApplyDevice(v.Revision, ExtensionUpdate{DeviceID: opts.DeviceID, Extension: "1001"}); err != nil {
				t.Fatal(err)
			}
			if err = opts.SettingsStore.DeleteDevice(t.Context(), opts.DeviceID); err != nil {
				t.Fatal(err)
			}
			b.listener.service.Close()
			b = openManagedBridge(t, start)
			if !b.View().Running || b.HasDevice(opts.DeviceID) || !b.HasDevice("other") {
				t.Fatal("deleting disabled primary stopped the remaining device")
			}
			if _, err = b.ApplyDevice(b.View().Revision, ExtensionUpdate{DeviceID: "other", Extension: "1002", Enabled: true, OutboundEnabled: true}); err != nil {
				t.Fatal("remaining account no longer editable", err)
			}
		})
	}
}
func TestMissingEnabledDeviceCannotAcceptRegistrations(t *testing.T) {
	opts := managedOptions(t)
	if err := opts.SettingsStore.DeleteDevice(t.Context(), opts.DeviceID); err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	b := openManagedBridge(t, opts)
	if b.View().Running {
		t.Fatal("started with orphaned account")
	}
	u := editView(b.View())
	u.Enabled = true
	if _, err := b.Apply(u); !errors.Is(err, ErrSIPInvalid) {
		t.Fatal("enabled orphaned account", err)
	}
}
