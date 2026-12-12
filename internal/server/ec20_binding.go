package server

import (
	"strings"

	"vocat/internal/device"
	"vocat/internal/pcsc"
	"vocat/internal/store"
	"vocat/internal/vowifi/integration"
)

func isEC20Config(cfg store.Device) bool {
	return cfg.DeviceBackend != pcsc.HardwareKind && store.NormalizeDeviceType(cfg.DeviceType) == store.DeviceTypePCIeEC20EC25
}

func pinnedEC20(cfg store.Device) bool {
	return isEC20Config(cfg) && strings.TrimSpace(cfg.ModemIMEI) != ""
}

// Discovery may use paths while bootstrapping an unread modem. User actions
// on an IMEI-bound modem must wait for a unique, confirmed identity.
func verifiedEC20(cfg store.Device, entries []device.Device) (device.Device, string, bool) {
	entry, err := integration.MatchPhysicalDevice(cfg, entries)
	if err != nil || entry.Snapshot == nil || strings.TrimSpace(entry.Snapshot.IMEI) != strings.TrimSpace(cfg.ModemIMEI) {
		return device.Device{ID: cfg.ID}, "", false
	}
	return entry, entry.ID, true
}

// Keep saved bindings as recovery hints. Project only live endpoints into
// status responses, and never replay stale form fields into another modem.
func projectEC20(cfg store.Device, entry *device.Device) store.Device {
	if !isEC20Config(cfg) {
		return cfg
	}
	cfg.Interface, cfg.ControlDevice, cfg.ATPort, cfg.USBPath = "", "", "", ""
	if entry != nil && entry.Discovered {
		c := entry.Candidate
		cfg.Interface, cfg.ATPort, cfg.USBPath = c.NetworkInterface, c.ATPort.OpenPath(), c.USBPath
		cfg.ControlDevice = c.QMIControl
		if cfg.DeviceBackend == "at" || cfg.ControlDevice == "" && cfg.DeviceBackend != "qmi" {
			cfg.ControlDevice = cfg.ATPort
		}
	}
	return cfg
}

func (s *Server) preserveEC20Binding(saved store.Device, next *store.Device) {
	if !pinnedEC20(saved) || !isEC20Config(*next) || (next.ModemIMEI != "" && next.ModemIMEI != saved.ModemIMEI) {
		return
	}
	next.ModemIMEI = saved.ModemIMEI
	binding := saved
	if entry, _, ok := s.physicalForConfig(saved); ok && entry.Candidate.DiscoveryIssue == "" {
		live := projectEC20(*next, &entry)
		if live.ATPort != "" && live.USBPath != "" && (live.DeviceBackend != "qmi" || (live.Interface != "" && live.ControlDevice != "")) {
			binding = live
		}
	}
	next.ATPort, next.USBPath, next.Interface, next.ControlDevice = binding.ATPort, binding.USBPath, binding.Interface, binding.ControlDevice
}
