//go:build linux

package modem

import (
	"os"
	"strings"
)

func NewSystemDiscoverer() Discoverer {
	return NewSystemDiscovererWithOptions(DiscoveryOptions{})
}

func NewSystemDiscovererWithOptions(options DiscoveryOptions) Discoverer {
	base := NewSysFSDiscoverer("/sys", "/dev")
	base.nativeEC20 = !strings.EqualFold(strings.TrimSpace(os.Getenv("VOCAT_EC20_DRIVER")), "legacy")
	return &ATProbingDiscoverer{
		Base:            base,
		Probe:           probeATPort,
		ProbeUnknownUSB: options.ProbeUnknownUSB,
	}
}
