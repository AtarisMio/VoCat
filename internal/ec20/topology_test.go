package ec20

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func sysDir(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func sysAttr(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

// As in Linux sysfs, the enumerated bus node points to a device with
// individual USB function directories. The serial string is not unique.
func fakeModem(t *testing.T, root, name, devnum string) string {
	t.Helper()
	physical := sysDir(t, root, "devices", "usb1", "1-3", name)
	node := filepath.Join(sysDir(t, root, "bus", "usb", "devices"), name)
	if err := os.Symlink(physical, node); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"idVendor": "2C7C", "idProduct": "0125", "busnum": "1", "devnum": devnum,
		"serial": "Android", "manufacturer": "Quectel", "product": "EC20",
	} {
		sysAttr(t, node, key, value)
	}
	return node
}

func fakeInterface(t *testing.T, node, number string, children ...string) string {
	t.Helper()
	dir := sysDir(t, node, filepath.Base(node)+":1."+number)
	sysAttr(t, dir, "bInterfaceNumber", "0"+number)
	for _, child := range children {
		sysDir(t, dir, child)
	}
	return dir
}

func TestInspectKeepsModemsSeparateDespiteIdenticalSerials(t *testing.T) {
	root := t.TempDir()
	fixtures := []struct {
		name, devnum, diag, at, network, control string
	}{
		{"1-3.1", "8", "ttyUSB6", "ttyUSB19", "wwan2", "cdc-wdm7"},
		{"1-3.2", "3", "ttyUSB2", "ttyUSB8", "wwan0", "cdc-wdm12"},
		{"1-3.3", "11", "ttyUSB9", "ttyUSB1", "wwan10", "cdc-wdm0"},
	}
	var nodes []string
	for _, f := range fixtures {
		node := fakeModem(t, root, f.name, f.devnum)
		nodes = append(nodes, node)
		fakeInterface(t, node, "0", f.diag+"/tty/"+f.diag)
		fakeInterface(t, node, "2", "tty/"+f.at, f.at, "ttyUSBinvalid")
		fakeInterface(t, node, "4", "net/"+f.network, "usbmisc/"+f.control)
	}
	for i, f := range fixtures {
		d, ok := Inspect(nodes[i])
		if !ok || d.Issue != "" || d.Path != nodes[i] || d.Generation != "1:"+f.devnum ||
			d.Serial != "Android" || d.AT != f.at || d.Control != f.control || d.Network != f.network {
			t.Fatalf("%s: wrong physical mapping: %+v", f.name, d)
		}
		if !slices.Equal(d.Ports, []TTY{{Name: f.diag, Interface: 0}, {Name: f.at, Interface: 2}}) {
			t.Fatalf("%s: wrong tty ownership, ordering or deduplication: %+v", f.name, d.Ports)
		}
		if !MatchesAT(d.Path, d.Generation, f.at) || MatchesAT(d.Path, d.Generation, fixtures[(i+1)%len(fixtures)].at) {
			t.Fatalf("%s: mismatched AT ownership", f.name)
		}
	}
}

func TestInspectIncompleteAndConflictingInterfaces(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		setup                       func(t *testing.T, node string)
		issue, at, network, control string
	}{
		{"missing AT", func(t *testing.T, n string) {
			fakeInterface(t, n, "0", "ttyUSB2")
			fakeInterface(t, n, "2", "ttyUSBnot-a-number")
		}, "at_port_missing", "", "", ""},
		{"invalid interface attribute", func(t *testing.T, n string) {
			sysAttr(t, fakeInterface(t, n, "2", "ttyUSB3"), "bInterfaceNumber", "zz")
		}, "at_port_missing", "", "", ""},
		{"two AT ports", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3", "tty/ttyUSB5")
		}, "ambiguous_at_port", "", "", ""},
		{"same tty claimed twice", func(t *testing.T, n string) {
			fakeInterface(t, n, "0", "ttyUSB3")
			fakeInterface(t, n, "2", "tty/ttyUSB3")
		}, "ambiguous_tty", "", "", ""},
		{"serial only", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
		}, "", "ttyUSB3", "", ""},
		{"ECM network only", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
			fakeInterface(t, n, "4", "net/usb1")
		}, "", "ttyUSB3", "usb1", ""},
		{"control and network on different functions", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
			fakeInterface(t, n, "4", "net/wwan3")
			fakeInterface(t, n, "5", "usbmisc/cdc-wdm2")
		}, "ambiguous_data_interface", "ttyUSB3", "", ""},
		{"two networks", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
			fakeInterface(t, n, "4", "net/wwan3", "net/wwan4", "usbmisc/cdc-wdm1")
		}, "ambiguous_data_interface", "ttyUSB3", "", ""},
		{"two controls", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
			fakeInterface(t, n, "4", "net/wwan3", "usbmisc/cdc-wdm1", "usbmisc/cdc-wdm4")
		}, "ambiguous_data_interface", "ttyUSB3", "", ""},
		{"MBIM is not QMI", func(t *testing.T, n string) {
			fakeInterface(t, n, "2", "ttyUSB3")
			dir := fakeInterface(t, n, "4", "net/wwan3", "usbmisc/cdc-wdm1")
			if err := os.Symlink("../drivers/cdc_mbim", filepath.Join(dir, "driver")); err != nil {
				t.Fatal(err)
			}
		}, "unsupported_mbim", "ttyUSB3", "wwan3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := fakeModem(t, t.TempDir(), "1-3.1", "8")
			tc.setup(t, node)
			d, ok := Inspect(node)
			if !ok || d.Issue != tc.issue || d.AT != tc.at || d.Network != tc.network || d.Control != tc.control {
				t.Fatalf("unexpected mapping: %+v", d)
			}
		})
	}
}

func TestMatchesATRechecksGenerationAndCurrentPort(t *testing.T) {
	node := fakeModem(t, t.TempDir(), "1-3.1", "9")
	tty := fakeInterface(t, node, "2", "ttyUSB4")
	if !MatchesAT(node, "1:9", "ttyUSB4") || MatchesAT(node, "", "ttyUSB4") {
		t.Fatal("expected an exact initial generation")
	}
	sysAttr(t, node, "devnum", "10")
	if MatchesAT(node, "1:9", "ttyUSB4") || !MatchesAT(node, "1:10", "ttyUSB4") {
		t.Fatal("accepted an old enumeration or rejected its replacement")
	}
	if err := os.Rename(filepath.Join(tty, "ttyUSB4"), filepath.Join(tty, "ttyUSB17")); err != nil {
		t.Fatal(err)
	}
	if MatchesAT(node, "1:10", "ttyUSB4") || !MatchesAT(node, "1:10", "ttyUSB17") {
		t.Fatal("did not recheck the live AT port")
	}
	if err := os.Remove(filepath.Join(node, "busnum")); err != nil {
		t.Fatal(err)
	}
	d, ok := Inspect(node)
	if !ok || d.Issue != "usb_enumeration_changed" || d.AT != "" || MatchesAT(node, "1:10", "ttyUSB17") {
		t.Fatal("trusted an incomplete enumeration")
	}
}

func TestInspectIgnoresOtherUSBDevices(t *testing.T) {
	for key, value := range map[string]string{"idVendor": "ffff", "idProduct": "ffff"} {
		t.Run(key, func(t *testing.T) {
			node := fakeModem(t, t.TempDir(), "1-3.1", "8")
			fakeInterface(t, node, "2", "ttyUSB3")
			sysAttr(t, node, key, value)
			if _, ok := Inspect(node); ok || MatchesAT(node, "1:8", "ttyUSB3") {
				t.Fatal("non-target device accepted")
			}
		})
	}
}
