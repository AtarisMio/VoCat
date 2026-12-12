package modem

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEC20AdapterClaimsOnceAndRejectsStaleOpen(t *testing.T) {
	mustMkdir := func(t *testing.T, p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(t *testing.T, p, v string) {
		t.Helper()
		mustMkdir(t, filepath.Dir(p))
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	usb := filepath.Join(root, "bus", "usb", "devices")
	dev := filepath.Join(usb, "1-3.3")
	for k, v := range map[string]string{"idVendor": "2c7c", "idProduct": "0125", "busnum": "1", "devnum": "8", "serial": "common"} {
		mustWrite(t, filepath.Join(dev, k), v)
	}
	for _, n := range []string{"2", "4"} {
		name := "1-3.3:1." + n
		path := filepath.Join(dev, name)
		mustWrite(t, filepath.Join(path, "bInterfaceNumber"), "0"+n)
		if n == "2" {
			mustMkdir(t, filepath.Join(path, "ttyUSB10"))
		} else {
			mustMkdir(t, filepath.Join(path, "net", "wwan7"))
			mustMkdir(t, filepath.Join(path, "usbmisc", "cdc-wdm4"))
		}
		if err := os.Symlink(path, filepath.Join(usb, name)); err != nil {
			t.Fatal(err)
		}
	}
	s := NewSysFSDiscoverer(root, filepath.Join(root, "dev"))
	scan := func() Candidate {
		list, err := s.Discover(context.Background())
		if err != nil || len(list) != 1 {
			t.Fatalf("scan %d: %v", len(list), err)
		}
		return list[0]
	}
	legacy := scan()
	s.nativeEC20 = true
	c := scan()
	if c.ID != legacy.ID || c.HardwareDriver() != "ec20-native" || legacy.HardwareDriver() != "" ||
		c.ATPort.Name != "ttyUSB10" || c.ATPort.EC20Generation != "1:8" || c.NetworkInterface != "wwan7" ||
		filepath.Base(c.QMIControl) != "cdc-wdm4" || c.DiscoveryIssue != "" {
		t.Fatalf("wrong hardware projection: %+v", c)
	}
	mustWrite(t, filepath.Join(dev, "devnum"), "15")
	if _, err := (SerialOpener{}).Open(context.Background(), c.ATPort); err == nil || !strings.Contains(err.Error(), "enumeration changed") {
		t.Fatalf("stale port was not fenced: %v", err)
	}
}
