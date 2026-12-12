package cellularpcm

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestFindMatchesOnlyTheModemUSBInterface(t *testing.T) {
	root := t.TempDir()
	sysRoot, devRoot := filepath.Join(root, "sys"), filepath.Join(root, "dev")
	modem := fakeUSBDevice(t, sysRoot, "1-2", "2c7c", "0125")
	other := fakeUSBDevice(t, sysRoot, "1-20", "2c7c", "0125")
	fakeSoundCard(t, sysRoot, devRoot, other, 0, "Other")
	fakeSoundCard(t, sysRoot, devRoot, modem, 1, "Modem")
	configuredPath := filepath.Join(sysRoot, "bus", "usb", "devices", "1-2")

	for _, selection := range []string{"", "hw:1,0", "hw:CARD=Modem,DEV=0"} {
		device, err := findDevice(sysRoot, devRoot, configuredPath, selection)
		if err != nil || device.card != 1 || device.pcm != 0 {
			t.Errorf("findDevice(selection %q) = %#v, %v", selection, device, err)
		}
	}
	for _, selection := range []string{"default", "hw:0,0", "hw:CARD=Other,DEV=0", "hw:1,1"} {
		if _, err := findDevice(sysRoot, devRoot, configuredPath, selection); err == nil {
			t.Errorf("selected unrelated or nonexistent audio device with %q", selection)
		}
	}
	if err := os.Remove(filepath.Join(devRoot, "snd", "pcmC1D0c")); err != nil {
		t.Fatal(err)
	}
	if _, err := findDevice(sysRoot, devRoot, configuredPath, ""); err == nil {
		t.Error("accepted playback-only modem audio")
	}
}

func fakeUSBDevice(t *testing.T, root, port, vendor, product string) string {
	t.Helper()
	device := filepath.Join(root, "devices", "usb1", port)
	for file, value := range map[string]string{"idVendor": vendor, "idProduct": product, "busnum": "1", "devnum": "4"} {
		fileFixture(t, filepath.Join(device, file), value)
	}
	symlinkFixture(t, device, filepath.Join(root, "bus", "usb", "devices", port))
	return device
}

func fakeSoundCard(t *testing.T, root, devRoot, device string, card int, id string) {
	t.Helper()
	class := filepath.Join(root, "class", "sound")
	intf := filepath.Join(device, filepath.Base(device)+":1.5")
	fileFixture(t, filepath.Join(intf, "bInterfaceClass"), "01")
	cardName := fmt.Sprintf("card%d", card)
	cardPath := filepath.Join(intf, "sound", cardName)
	fileFixture(t, filepath.Join(cardPath, "id"), id)
	symlinkFixture(t, intf, filepath.Join(cardPath, "device"))
	symlinkFixture(t, cardPath, filepath.Join(class, cardName))
	for _, name := range []string{fmt.Sprintf("pcmC%dD0c", card), fmt.Sprintf("pcmC%dD0p", card), fmt.Sprintf("controlC%d", card)} {
		node := filepath.Join(cardPath, name)
		if err := os.MkdirAll(node, 0700); err != nil {
			t.Fatal(err)
		}
		symlinkFixture(t, node, filepath.Join(class, name))
		symlinkFixture(t, "/dev/null", filepath.Join(devRoot, "snd", name))
	}
}

func fileFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func symlinkFixture(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
