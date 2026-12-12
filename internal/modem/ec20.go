package modem

import (
	"errors"
	"fmt"
	"path/filepath"
	"syscall"

	"vocat/internal/ec20"
	"vocat/internal/ec20/serial"
)

// Use the same logical device IDs and the same AT client contract as the
// generic discovery path. The native driver owns only USB and tty operations.
func (d *SysFSDiscoverer) ec20Candidate(hw ec20.Device) Candidate {
	name := filepath.Base(hw.Path)
	manufacturer, product := normalizeUSBIdentity(ec20.VendorID, ec20.ProductID, hw.Manufacturer, hw.Product)
	c := Candidate{
		ID:       candidateID(ec20.VendorID, ec20.ProductID, hw.Serial, name),
		VendorID: ec20.VendorID, ProductID: ec20.ProductID,
		Manufacturer: manufacturer, Product: product, SerialNumber: hw.Serial,
		USBPath: hw.Path, USBGeneration: hw.Generation, DiscoveryIssue: hw.Issue,
		NetworkInterface: hw.Network,
	}
	if hw.Control != "" {
		c.QMIControl = filepath.Join(d.DevRoot, hw.Control)
	}
	for _, tty := range hw.Ports {
		p := Port{Name: tty.Name, Path: filepath.Join(d.DevRoot, tty.Name),
			InterfaceNumber: tty.Interface, Role: quecPortRole(tty.Interface, tty.Name)}
		if tty.Name == hw.AT {
			p.Role = PortRoleAT
			p.EC20USB = hw.Path
			p.EC20Generation = hw.Generation
			c.ATPort = p
		}
		c.Ports = append(c.Ports, p)
	}
	return c
}

func (c Candidate) HardwareDriver() string {
	if c.ATPort.EC20USB != "" {
		return "ec20-native"
	}
	return ""
}

func openEC20(p Port, baud int) (Transport, error) {
	current := func() bool {
		return ec20.MatchesAT(p.EC20USB, p.EC20Generation, filepath.Base(p.OpenPath()))
	}
	stale := errors.New("EC20 USB enumeration changed, rediscovery required")
	if !current() {
		return nil, stale
	}
	fd, err := serial.Open(p.OpenPath(), baud)
	if err != nil {
		if errors.Is(err, syscall.EBUSY) {
			return nil, fmt.Errorf("%w: %w", ErrATPortBusy, err)
		}
		return nil, err
	}
	if !current() {
		_ = fd.Close()
		return nil, stale
	}
	return fd, nil
}
