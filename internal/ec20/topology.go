// Package ec20 resolves the endpoints of a single Quectel USB modem directly
// from Linux sysfs. It is independent of the application and its saved paths.
package ec20

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	VendorID    = "2c7c"
	ProductID   = "0125"
	ATInterface = 2
)

type TTY struct {
	Name      string
	Interface int
}

type Device struct {
	Path, Generation, Serial, Manufacturer, Product string
	Ports                                           []TTY
	AT, Control, Network, Issue                     string
}

func attr(dir, key string) string {
	b, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func generation(path string) string {
	bus, dev := attr(path, "busnum"), attr(path, "devnum")
	if bus == "" || dev == "" {
		return ""
	}
	return bus + ":" + dev
}

func children(path, prefix string) []string {
	entries, _ := os.ReadDir(path)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// Inspect returns false for other hardware. Never guess a port by adding an
// offset to another modem's tty number, or by using a shared USB serial alias.
func Inspect(path string) (Device, bool) {
	if !strings.EqualFold(attr(path, "idVendor"), VendorID) ||
		!strings.EqualFold(attr(path, "idProduct"), ProductID) {
		return Device{}, false
	}
	d := Device{Path: path, Generation: generation(path), Serial: attr(path, "serial"),
		Manufacturer: attr(path, "manufacturer"), Product: attr(path, "product")}
	ttys := make(map[string]int)
	var numAT, numData int
	for _, name := range children(path, filepath.Base(path)+":") {
		dir := filepath.Join(path, name)
		n, err := strconv.ParseUint(attr(dir, "bInterfaceNumber"), 16, 8)
		if err != nil {
			continue
		}
		for _, sub := range []string{dir, filepath.Join(dir, "tty")} {
			for _, tty := range children(sub, "ttyUSB") {
				if _, err := strconv.ParseUint(strings.TrimPrefix(tty, "ttyUSB"), 10, 32); err != nil {
					continue
				}
				if prev, exists := ttys[tty]; exists {
					if prev != int(n) {
						return Device{Path: path, Issue: "ambiguous_tty"}, true
					}
					continue
				}
				ttys[tty] = int(n)
				d.Ports = append(d.Ports, TTY{tty, int(n)})
				if n == ATInterface {
					numAT++
					d.AT = tty
				}
			}
		}
		net := children(filepath.Join(dir, "net"), "")
		ctl := children(filepath.Join(dir, "usbmisc"), "cdc-wdm")
		if len(net)+len(ctl) == 0 {
			continue
		}
		// Control and data must belong to the same USB function. An ECM
		// interface can be network-only. A second function is ambiguous.
		numData++
		if len(net) > 1 || len(ctl) > 1 {
			numData++
		}
		if len(net) == 1 {
			d.Network = net[0]
		}
		if len(ctl) == 1 {
			if driver, err := os.Readlink(filepath.Join(dir, "driver")); err == nil && filepath.Base(driver) == "cdc_mbim" {
				d.Issue = "unsupported_mbim"
			} else {
				d.Control = ctl[0]
			}
		}
	}
	if d.Generation == "" || generation(path) != d.Generation {
		return Device{Path: path, Issue: "usb_enumeration_changed"}, true
	}
	sort.Slice(d.Ports, func(i, j int) bool { return d.Ports[i].Interface < d.Ports[j].Interface })
	if numData > 1 {
		d.Network = ""
		d.Control = ""
		d.Issue = "ambiguous_data_interface"
	}
	if numAT != 1 {
		d.AT = ""
		d.Issue = "at_port_missing"
		if numAT > 1 {
			d.Issue = "ambiguous_at_port"
		}
	}
	return d, true
}

// MatchesAT fences a file descriptor against an unplug/replug between the
// scan and open. The caller repeats this check after acquiring the descriptor.
func MatchesAT(path, generation, tty string) bool {
	d, ok := Inspect(path)
	return ok && generation != "" && d.Generation == generation && d.AT != "" && d.AT == tty
}
