package main

import (
	"context"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

type ec20TestProbe struct {
	t       *testing.T
	entries []device.Device
	reply   string
	probes  int
	after   func()
}

func (p *ec20TestProbe) List() []device.Device { return p.entries }
func (p *ec20TestProbe) ExecuteAT(_ context.Context, id, command string) (modem.Response, error) {
	if id != "usb-3" || command != "AT+CGSN" {
		p.t.Fatal("unexpected command or physical endpoint")
	}
	p.probes++
	if p.after != nil {
		p.after()
	}
	return modem.Response{Lines: []string{p.reply}, Final: "OK"}, nil
}

func TestRefreshEC20PathsOnlyPersistsVerifiedHardware(t *testing.T) {
	ctx := t.Context()
	db := newRegionTestStore(t)
	saved := store.Device{
		ID: "original", Name: "modem", DeviceType: store.DeviceTypePCIeEC20EC25, DeviceBackend: "qmi",
		ModemIMEI: "111111111111111", Interface: "wwan0", ControlDevice: "/dev/cdc-wdm0",
		ATPort: "/dev/ttyUSB2", USBPath: "1-1",
	}
	if err := db.UpsertDevice(ctx, saved); err != nil {
		t.Fatal(err)
	}
	other := saved
	other.ID, other.Name, other.ModemIMEI = "second", "other", "222222222222222"
	if err := db.UpsertDevice(ctx, other); err != nil {
		t.Fatal(err)
	}
	snapshot := device.Snapshot{DeviceID: "usb-3", Port: "/dev/ttyUSB10", IMEI: saved.ModemIMEI, Responsive: true, UpdatedAt: time.Now()}
	scanned := device.Device{ID: snapshot.DeviceID, Discovered: true, Candidate: modem.Candidate{
		VendorID: "2c7c", ProductID: "0125", USBGeneration: "1:8", USBPath: "1-3",
		ATPort: modem.Port{Path: snapshot.Port}, QMIControl: "/dev/cdc-wdm2", NetworkInterface: "wwan2",
	}}
	moved := scanned
	moved.Snapshot = &snapshot
	sibling := device.Device{ID: "usb-1", Discovered: true, Snapshot: &device.Snapshot{IMEI: other.ModemIMEI}, Candidate: modem.Candidate{
		VendorID: "2c7c", ProductID: "0125", USBGeneration: "1:7", USBPath: other.USBPath,
		ATPort: modem.Port{Path: other.ATPort}, QMIControl: other.ControlDevice, NetworkInterface: other.Interface,
	}}
	for _, tc := range []struct {
		name   string
		setup  func(*ec20TestProbe)
		probes int
	}{
		{"disconnected", func(p *ec20TestProbe) { p.entries[1].Discovered = false }, 0},
		{"different generation", func(p *ec20TestProbe) { p.entries[1].Candidate.USBGeneration = "1:10" }, 0},
		{"different QMI", func(p *ec20TestProbe) { p.entries[1].Candidate.QMIControl = "/dev/cdc-wdm7" }, 0},
		{"unavailable netdev", func(p *ec20TestProbe) { p.entries[1].Candidate.NetworkInterface = "" }, 0},
		{"duplicate IMEI", func(p *ec20TestProbe) { p.entries[0].Snapshot = &snapshot }, 0},
		{"reused AT node", func(p *ec20TestProbe) { p.entries[0].Candidate.ATPort = scanned.Candidate.ATPort }, 0},
		{"old snapshot", func(p *ec20TestProbe) { old := snapshot; old.UpdatedAt = time.Time{}; p.entries[1].Snapshot = &old }, 0},
		{"cached IMEI", func(p *ec20TestProbe) { p.reply = other.ModemIMEI }, 1},
		{"reconnected during verification", func(p *ec20TestProbe) { p.after = func() { p.entries[1].Candidate.USBGeneration = "1:12" } }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &ec20TestProbe{t: t, entries: []device.Device{sibling, moved}, reply: snapshot.IMEI}
			tc.setup(p)
			if err := refreshEC20Paths(ctx, db, p, []store.Device{saved, other}, scanned, &snapshot); err != nil {
				t.Fatal(err)
			}
			d, err := db.Device(ctx, saved.ID)
			if err != nil || d.EC20Paths() != saved.EC20Paths() || p.probes != tc.probes {
				t.Fatalf("changed or probed stale binding: %d probes, %v", p.probes, err)
			}
		})
	}
	p := &ec20TestProbe{t: t, entries: []device.Device{sibling, moved}, reply: snapshot.IMEI}
	if err := refreshEC20Paths(ctx, db, p, []store.Device{saved, other}, scanned, &snapshot); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Device(ctx, saved.ID)
	if err != nil || updated.EC20Paths() != ec20Paths(scanned.Candidate) {
		t.Fatal("new hardware binding was not saved")
	}
	if unchanged, err := db.Device(ctx, other.ID); err != nil || unchanged.EC20Paths() != other.EC20Paths() {
		t.Fatal("sibling binding changed")
	}
	if err := refreshEC20Paths(ctx, db, p, []store.Device{updated, other}, scanned, &snapshot); err != nil || p.probes != 1 {
		t.Fatal("unchanged binding triggered another serial probe")
	}
}
