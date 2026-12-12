package store

import (
	"reflect"
	"testing"
)

func TestRefreshEC20PathsPreservesConfigurationAndDetectsStaleWrites(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	saved := Device{
		ID: "ec20-a", Name: "initial", DeviceType: DeviceTypePCIeEC20EC25, DeviceBackend: "qmi",
		ModemIMEI: "111111111111111", Interface: "wwan0", ControlDevice: "/dev/cdc-wdm0",
		ATPort: "/dev/ttyUSB2", USBPath: "1-1", SMSEnabled: true, VoWiFiEnabled: true,
	}
	put := func(d Device) {
		t.Helper()
		if err := db.UpsertDevice(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	get := func() Device {
		t.Helper()
		d, err := db.Device(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	put(saved)
	moved := EC20Paths{Interface: "wwan2", ControlDevice: "/dev/cdc-wdm2", ATPort: "/dev/ttyUSB10", USBPath: "1-3"}
	edit := get()
	edit.Name = "renamed"
	edit.APN = "other"
	edit.VoWiFiEnabled = false
	put(edit)
	want := get()
	if updated, err := db.RefreshEC20Paths(ctx, saved, moved); err != nil || !updated {
		t.Fatalf("move = %v, %v", updated, err)
	}
	want.Interface, want.ControlDevice, want.ATPort, want.USBPath = moved.Interface, moved.ControlDevice, moved.ATPort, moved.USBPath
	if !reflect.DeepEqual(get(), want) {
		t.Fatal("move overwrote unrelated configuration")
	}
	stale := moved
	stale.Interface = "wwan3"
	if updated, err := db.RefreshEC20Paths(ctx, saved, stale); err != nil || updated {
		t.Fatal("stale update overwrote newer hardware paths")
	}
	second := want
	second.ID = "duplicate"
	put(second)
	if updated, err := db.RefreshEC20Paths(ctx, want, stale); err != nil || updated {
		t.Fatal("updated while an IMEI had multiple saved owners")
	}
	if !reflect.DeepEqual(get(), want) {
		t.Fatal("binding changed despite conflicting update")
	}
	if _, err := db.db.ExecContext(ctx, "CREATE TRIGGER reject_device_writes BEFORE UPDATE ON devices BEGIN SELECT RAISE(ABORT, 'unexpected update'); END"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteDevice(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if updated, err := db.RefreshEC20Paths(ctx, want, moved); err != nil || updated {
		t.Fatal("unchanged paths caused a write")
	}
}
