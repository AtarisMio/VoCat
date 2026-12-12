package server

import (
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vocat/internal/sipbridge"
	"vocat/internal/store"
)

func TestSIPDeviceIdentityChangesRequireDisabledAccount(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	first, other := strings.Repeat("0", 15), strings.Repeat("1", 15)
	for id, imei := range map[string]string{"primary": first, "secondary": other} {
		if err := db.UpsertDevice(ctx, store.Device{ID: id, Name: id, ModemIMEI: imei}); err != nil {
			t.Fatal(err)
		}
	}
	bridge, err := sipbridge.Start(ctx, sipbridge.Options{SettingsStore: db, WebSetup: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	view, err := bridge.Setup(sipbridge.SetupRequest{DeviceID: "primary", ListenIP: "127.0.0.1", LAN: "127.0.0.1/32", Port: 5061, Extension: "1001", Password: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	view, err = bridge.ApplyDevice(view.Revision, sipbridge.ExtensionUpdate{DeviceID: "secondary", Extension: "1002", Password: rand.Text(), Enabled: true, OutboundEnabled: true})
	if err != nil || view.Enabled {
		t.Fatal("fixture must have active accounts and a stopped listener", err)
	}
	wifi := &fakeVoWiFiController{}
	s := &Server{store: db, sipSettings: bridge, vowifi: wifi, logger: regionTestLogger(), maxRequestBodyBytes: 4096}
	check := func(method, id, imei string, want int) {
		t.Helper()
		body := `{"config":{"name":"renamed","modem_imei":"` + imei + `"}}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/devices/"+id, strings.NewReader(body))
		s.handleDevicePath(rec, req, id, nil)
		if rec.Code != want || (want == http.StatusConflict && !strings.Contains(rec.Body.String(), "sip_device_in_use")) {
			t.Fatalf("%s %s returned %d, want %d", method, id, rec.Code, want)
		}
	}
	check(http.MethodPut, "primary", first, http.StatusOK)
	check(http.MethodPut, "primary", strings.Repeat("2", 15), http.StatusConflict)
	check(http.MethodDelete, "primary", "", http.StatusConflict)
	check(http.MethodDelete, "secondary", "", http.StatusConflict)
	if len(wifi.unregistered) > 0 {
		t.Fatal("blocked delete unregistered a live modem")
	}
	saved, err := db.Device(ctx, "primary")
	if err != nil || saved.ModemIMEI != first || saved.Name != "renamed" {
		t.Fatal("blocked rebind changed the device")
	}
	primary := sipbridge.ExtensionUpdate{DeviceID: "primary", Extension: "1001"}
	view, err = bridge.ApplyDevice(view.Revision, primary)
	if err != nil {
		t.Fatal(err)
	}
	check(http.MethodPut, "primary", strings.Repeat("2", 15), http.StatusOK)
	primary.Enabled = true
	if _, err = bridge.ApplyDevice(view.Revision, primary); !errors.Is(err, sipbridge.ErrSIPRevisionConflict) {
		t.Fatal("a stale account form could re-enable after rebind", err)
	}
	check(http.MethodDelete, "primary", "", http.StatusOK)
	if _, err = bridge.ApplyDevice(bridge.View().Revision, primary); !errors.Is(err, sipbridge.ErrSIPInvalid) {
		t.Fatal("enabled a missing device", err)
	}
	_, err = bridge.ApplyDevice(bridge.View().Revision, sipbridge.ExtensionUpdate{DeviceID: "secondary"})
	if err != nil {
		t.Fatal(err)
	}
	check(http.MethodDelete, "secondary", "", http.StatusOK)
}

func TestSIPPreventsRecreatingLegacyDeviceIDWithLiveCredentials(t *testing.T) {
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDevice(t.Context(), store.Device{ID: "prior", Name: "Original"}); err != nil {
		t.Fatal(err)
	}
	bridge, err := sipbridge.Start(t.Context(), sipbridge.Options{SettingsStore: db, WebSetup: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bridge.Setup(sipbridge.SetupRequest{DeviceID: "prior", ListenIP: "127.0.0.1", LAN: "127.0.0.1/32", Port: 5061, Extension: "1001", Password: rand.Text()}); err != nil {
		t.Fatal(err)
	}
	// Simulate deletion by an older version that did not check SIP bindings.
	if err := db.DeleteDevice(t.Context(), "prior"); err != nil {
		t.Fatal(err)
	}
	controller := &discoverySnapshotController{}
	s := &Server{store: db, sipSettings: bridge, devices: controller, logger: regionTestLogger(), maxRequestBodyBytes: 4096}
	req := httptest.NewRequest(http.MethodPost, "/api/devices", strings.NewReader(`{"config":{"id":" prior ","device_type":"pcie_ec20_ec25"}}`))
	rec := httptest.NewRecorder()
	s.handleDevices(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "sip_device_in_use") || controller.discoverCalls != 0 {
		t.Fatalf("recreate status %d, discovery count %d", rec.Code, controller.discoverCalls)
	}
}
