package sipbridge

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"testing"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

func managedOptions(t *testing.T) Options {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDevice(t.Context(), store.Device{ID: "test-modem", Name: "Test modem"}); err != nil {
		t.Fatal(err)
	}
	return Options{
		SettingsStore: db,
		DeviceID:      "test-modem",
		Endpoint: endpoint.Config{
			Listen: freeAddress(t), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
			Extension: "1001", Password: rand.Text(),
		},
	}
}

func freeAddress(t *testing.T) netip.AddrPort {
	t.Helper()
	conn := listenWireUDP(t)
	addr := conn.LocalAddr().(*net.UDPAddr).AddrPort()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func openManagedBridge(t *testing.T, options Options) *Bridge {
	t.Helper()
	b, err := Start(t.Context(), options, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if service := b.listener.service; service != nil {
			service.Close()
		}
	})
	return b
}

func editView(view SettingsView) SettingsUpdate {
	return SettingsUpdate{
		Enabled: view.Enabled, Revision: view.Revision, Port: view.Port, Extension: view.Extension,
		Transport: view.Transport, MTLS: view.MTLS, SRTP: view.SRTP,
	}
}

func TestSIPSettingsCredentialAndPortPersist(t *testing.T) {
	options := managedOptions(t)
	b := openManagedBridge(t, options)
	initial := b.View()
	if !initial.Running || !initial.PasswordSet || !initial.Configured {
		t.Fatal("did not adopt existing listener")
	}
	update := editView(initial)
	update.Extension = "2002"
	if _, err := b.Apply(update); !errors.Is(err, ErrSIPPasswordRequired) {
		t.Fatal("accepted new extension with old Digest verifier")
	}
	update.Password = rand.Text()
	rotated, err := b.Apply(update)
	if err != nil || !rotated.Running || rotated.Extension != update.Extension {
		t.Fatalf("same-port rotation failed: %v", err)
	}
	if _, err := b.Apply(update); !errors.Is(err, ErrSIPRevisionConflict) {
		t.Fatal("a stale edit overwrote a password change")
	}
	verifier, err := (endpoint.Config{Extension: update.Extension, Password: update.Password}).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	move := editView(rotated)
	move.Port = int(freeAddress(t).Port())
	moved, err := b.Apply(move)
	if err != nil || moved.Port != move.Port || !moved.Running {
		t.Fatalf("changing port with blank password failed: %v", err)
	}
	if b.listener.current.Verifier != verifier {
		t.Fatal("blank password changed the verifier")
	}
	raw, err := json.Marshal(moved)
	if err != nil || bytes.Contains(raw, []byte(verifier)) || bytes.Contains(raw, []byte(update.Password)) {
		t.Fatal("credential exposed in SIP view")
	}
	saved, err := options.SettingsStore.AppSetting(t.Context(), b.listener.key)
	if err != nil || !saved.Sensitive || bytes.Contains(saved.Value, []byte(update.Password)) {
		t.Fatal("unexpected SIP credential storage")
	}
	b.listener.service.Close()
	restarted := openManagedBridge(t, options)
	reloaded := restarted.View()
	if !reloaded.Running || reloaded.Port != moved.Port || reloaded.Extension != moved.Extension || restarted.listener.current.Verifier != verifier {
		t.Fatal("restart lost the applied extension settings")
	}
	disable := editView(reloaded)
	disable.Enabled = false
	disabled, err := restarted.Apply(disable)
	if err != nil || disabled.Running || disabled.Enabled {
		t.Fatal("SIP listener did not stop")
	}
	restarted = openManagedBridge(t, options)
	if view := restarted.View(); view.Enabled || view.Running {
		t.Fatal("restart re-enabled disabled SIP listener")
	}
	enable := editView(restarted.View())
	enable.Enabled = true
	if view, err := restarted.Apply(enable); err != nil || !view.Running {
		t.Fatal("re-enabling SIP did not start the listener")
	}
}

func TestSIPSettingsRejectBusyUnsafeAndFailedChanges(t *testing.T) {
	options := managedOptions(t)
	b := openManagedBridge(t, options)
	initial := b.View()
	update := editView(initial)
	update.Port = int(listenWireUDP(t).LocalAddr().(*net.UDPAddr).Port)
	release, ok := b.ClaimMedia(options.DeviceID, "active")
	if !ok {
		t.Fatal("claiming media failed")
	}
	if _, err := b.Apply(update); !errors.Is(err, ErrSIPBusy) {
		t.Fatal("reconfigured during an active media claim")
	}
	release()
	if _, err := b.Apply(update); !errors.Is(err, ErrSIPPortUnavailable) || !reflect.DeepEqual(b.View(), initial) {
		t.Fatal("port conflict lost the old listener or settings")
	}
	for _, change := range []func(*SettingsUpdate){
		func(u *SettingsUpdate) { u.SRTP = true },
		func(u *SettingsUpdate) { u.MTLS = true },
		func(u *SettingsUpdate) { u.Transport = "invalid" },
		func(u *SettingsUpdate) { u.Port = 65536 },
		func(u *SettingsUpdate) { u.Password = "short" },
	} {
		unsafe := editView(initial)
		change(&unsafe)
		if _, err := b.Apply(unsafe); !errors.Is(err, ErrSIPInvalid) || !reflect.DeepEqual(b.View(), initial) {
			t.Fatal("unsafe edit accepted or changed listener")
		}
	}
	tls := editView(initial)
	tls.Transport = "tls"
	if _, err := b.Apply(tls); !errors.Is(err, ErrSIPTLSInvalid) || !reflect.DeepEqual(b.View(), initial) {
		t.Fatal("accepted TLS without server keypair")
	}
	if err := options.SettingsStore.Close(); err != nil {
		t.Fatal(err)
	}
	reset := editView(initial)
	reset.Password = hex.EncodeToString([]byte(rand.Text()))
	previous := b.listener.current
	if _, err := b.Apply(reset); err == nil || !reflect.DeepEqual(b.View(), initial) || !reflect.DeepEqual(b.listener.current, previous) {
		t.Fatal("failed write did not restore the original listener and verifier")
	}
}
