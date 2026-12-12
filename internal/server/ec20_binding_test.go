package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

func TestEC20RuntimeBindingAndConfigSave(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := store.Device{ID: "red", Name: "red", ModemIMEI: "000000000000001", DeviceType: store.DeviceTypePCIeEC20EC25,
		Interface: "wwan0", ControlDevice: "/dev/cdc-wdm0", ATPort: "/dev/ttyUSB2", USBPath: "1-3.1", DeviceBackend: "qmi"}
	if err := db.UpsertDevice(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	occupant := device.Device{ID: cfg.ID, Discovered: true, Snapshot: &device.Snapshot{IMEI: "000000000000002"},
		Candidate: modem.Candidate{NetworkInterface: "wwan0", USBPath: cfg.USBPath, ATPort: modem.Port{Path: cfg.ATPort}}}
	current := device.Device{ID: "usb-3", Discovered: true, Snapshot: &device.Snapshot{IMEI: cfg.ModemIMEI, Responsive: true},
		Candidate: modem.Candidate{NetworkInterface: "wwan2", USBPath: "1-3.3", QMIControl: "/dev/cdc-wdm2",
			ATPort: modem.Port{Path: "/dev/ttyUSB10", EC20USB: "1-3.3", EC20Generation: "1:12"}}}
	s := &Server{store: db, maxRequestBodyBytes: 1 << 20, logger: regionTestLogger(), devices: pcscMappingDevices{entries: []device.Device{occupant, current}}}
	e, id, ok := s.physicalForConfig(cfg)
	if !ok || id != current.ID {
		t.Fatal("recycled logical ID won over live IMEI")
	}
	want := store.EC20Paths{Interface: "wwan2", ControlDevice: "/dev/cdc-wdm2", ATPort: "/dev/ttyUSB10", USBPath: "1-3.3"}
	for _, m := range []map[string]any{s.configuredDeviceSummary(cfg, &e), s.configuredDeviceOverview(cfg, e, true)} {
		if m["interface"] != want.Interface || m["at_port"] != want.ATPort || m["usb_path"] != want.USBPath ||
			m["control_device"] != want.ControlDevice || m["hardware_driver"] != "ec20-native" {
			t.Fatal("incorrect live endpoints")
		}
	}
	save := func(name string) {
		data := storedDeviceConfig(cfg)
		data["name"] = name
		body, _ := json.Marshal(map[string]any{"config": data})
		r := httptest.NewRequest(http.MethodPut, "/api/devices/red", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handleDevicePath(w, r, cfg.ID, nil)
		if w.Code != 200 {
			t.Fatalf("save HTTP %d: %s", w.Code, w.Body)
		}
		saved, err := db.Device(ctx, cfg.ID)
		if err != nil || saved.Name != name || saved.EC20Paths() != want {
			t.Fatalf("save %s: %+v %v", name, saved.EC20Paths(), err)
		}
	}
	save("renamed")
	duplicate := current
	duplicate.ID = "usb-other"
	unknown := current
	unknown.Snapshot = nil
	for _, list := range [][]device.Device{{occupant}, {occupant, unknown}, {current, duplicate}} {
		s.devices = pcscMappingDevices{entries: list}
		if _, _, present := s.physicalForConfig(cfg); present {
			t.Fatal("ambiguous, unverifiable or conflicting identity accepted")
		}
	}
	empty := s.configuredDeviceOverview(cfg, device.Device{}, false)
	for _, k := range []string{"interface", "at_port", "control_device", "usb_path", "hardware_driver"} {
		if empty[k] != "" {
			t.Fatalf("offline %s=%v", k, empty[k])
		}
	}
	cfg.Interface, cfg.ATPort, cfg.ControlDevice, cfg.USBPath = "", "", "", ""
	save("offline")
}

func TestEC20RatesResetWhenLinkChanges(t *testing.T) {
	now := time.Now()
	tracker := newLiveNetTracker()
	for i, link := range []string{"wwan0|1:2", "wwan2|1:3", "wwan2|1:6"} {
		n := uint64(i+1) * 10000
		at := now.Add(time.Duration(2*i) * time.Second)
		rx, tx, r, tb, status := tracker.recordLink("red", link, n, n, at)
		if status != "waiting_sample" || rx != 0 || tx != 0 || r != 0 || tb != 0 {
			t.Fatal("mixed counter baselines")
		}
		rx, tx, _, _, _ = tracker.recordLink("red", link, n+10, n+1, at.Add(time.Second))
		if rx != 10 || tx != 1 {
			t.Fatal("wrong rate on stable link")
		}
	}
}
