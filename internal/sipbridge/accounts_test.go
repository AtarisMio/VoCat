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

	"vocat/internal/sipbridge/endpoint"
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

func TestYakSMSNeverFallsBack(t *testing.T) {
	_, b, u := accountsFixture(t)
	u.AdditionalExtensions[1].Enabled = false
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	if got := b.SMSRoute("cell-a", "push"); got.Extension != "" {
		t.Fatal("plaintext SIP accepted")
	}
	// A stopped TLS listener may retain pending references, never send.
	b.listener.service.Close()
	b.listener.current.Transport = "tls"
	for _, id := range []string{"unknown", "cell-b"} {
		if got := b.SMSRoute(id, "push"); got.Extension != "" {
			t.Fatal("unexpected fallback")
		}
	}
	route := b.SMSRoute("cell-a", "push")
	if route.Extension != "1002" || route.Registered || route.Revision == "" || route.Revision == b.listener.current.AdditionalExtensions[0].Verifier {
		t.Fatal("wrong recipient snapshot")
	}
	if route.Revision == b.SMSRoute("cell-a", "replacement").Revision {
		t.Fatal("replacement phone inherited queue")
	}
	b.listener.current.AdditionalExtensions[0].Verifier = rand.Text()
	if route.Revision == b.SMSRoute("cell-a", "push").Revision {
		t.Fatal("replacement credentials inherited queue")
	}
	if err := b.SendDeviceSMS(t.Context(), route, "sender", "body"); !errors.Is(err, endpoint.ErrMessageOffline) {
		t.Fatal("sent to a stale route")
	}
}

func TestYakSMSInvalidSenderOnlyAnonymizesTheAddress(t *testing.T) {
	for sender, want := range map[string]string{"+12345": "+12345", "Example": "Example", "示例品牌": "anonymous", "name@host": "anonymous", "bad\r\nInjected": "anonymous"} {
		if sipSender(sender) != want {
			t.Error("unsafe or altered sender")
		}
	}
}

func TestYakSMSAlertNeverPostsMessage(t *testing.T) {
	calls := make(chan bool, 2)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		calls <- r.URL.Path == "/v1/alert" && r.Method == "POST" && r.Header.Get("Authorization") != "" && json.NewDecoder(r.Body).Decode(&p) == nil && p != nil && len(p) == 0
		w.WriteHeader(http.StatusNoContent)
	}))
	defer relay.Close()
	client, err := yakpush.NewSelfHosted(relay.URL, rand.Text()+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{push: client}
	if err := b.AlertSMS(t.Context()); err != nil || len(calls) != 1 || !<-calls {
		t.Fatal("offline alert must use only an empty payload", err)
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

func TestYakSMSPreviewRejectsStaleRoute(t *testing.T) {
	_, b, u := accountsFixture(t)
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	b.listener.service.Close()
	b.listener.current.Transport = "tls"
	calls := make(chan bool, 10)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		calls <- r.URL.Path == "/v1/alert" && json.NewDecoder(r.Body).Decode(&payload) == nil && len(payload) == 2 && payload["title"] == "Card A" && payload["body"] == "Body"
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(relay.Close)
	client, err := yakpush.NewSelfHosted(relay.URL, rand.Text()+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	b.push = client
	route := b.SMSRoute("cell-a", "environment")
	send := func(route SMSRoute) error {
		return b.PreviewSMS(t.Context(), route, "Card A", "Body")
	}
	if err := send(route); err != nil || len(calls) != 1 || !<-calls {
		t.Fatal("valid preview did not reach ordinary alert endpoint", err)
	}
	stale := route
	stale.Extension = "1003"
	if send(stale) != ErrSMSNotReady || send(SMSRoute{}) != ErrSMSNotReady {
		t.Fatal("submitted missing or wrong extension")
	}
	stale = route
	stale.DeviceID = "cell-b"
	if send(stale) != ErrSMSNotReady {
		t.Fatal("submitted wrong device")
	}
	b.listener.current.AdditionalExtensions[0].Verifier = rand.Text()
	if send(route) != ErrSMSNotReady || len(calls) != 0 {
		t.Fatal("stale previews reached the relay")
	}
}
