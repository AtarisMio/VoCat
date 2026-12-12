package server

import (
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"vocat/internal/device"
)

type hostCellularPerf struct {
	Interfaces []string           `json:"interfaces"`
	RxBytes    uint64             `json:"rx_bytes"`
	TxBytes    uint64             `json:"tx_bytes"`
	Available  bool               `json:"available"`
	Links      []hostCellularLink `json:"links"`
}

type hostCellularLink struct {
	Interface string   `json:"interface"`
	DeviceIDs []string `json:"device_ids"`
	RxBytes   uint64   `json:"rx_bytes"`
	TxBytes   uint64   `json:"tx_bytes"`
	RxBps     float64  `json:"rx_bps"`
	TxBps     float64  `json:"tx_bps"`
	Available bool     `json:"available"`
}

type hostCellularCounters struct {
	ifIndex   int
	rx, tx    uint64
	deviceIDs []string
}

type hostCellularNetSample struct {
	ifIndex int
	hostNetSample
}

type hostCellularNetSampler struct {
	links map[string]hostCellularNetSample
}

// Use the currently discovered modem interfaces. The name saved in a device
// configuration may now belong to a different modem after USB re-enumeration.
func hostCellularInterfaces(devices []device.Device) map[string][]string {
	names := make(map[string][]string)
	for _, modem := range devices {
		if name := strings.TrimSpace(modem.Candidate.NetworkInterface); modem.Discovered && name != "" {
			names[name] = append(names[name], modem.ID)
		}
	}
	return names
}

func readHostCellularCounters(devices []device.Device) map[string]hostCellularCounters {
	names := hostCellularInterfaces(devices)
	counters := make(map[string]hostCellularCounters, len(names))
	for name, ids := range names {
		link, err := net.InterfaceByName(name)
		if err != nil {
			continue
		}
		rx, tx, err := netIfCounters(name)
		if err == nil {
			counters[name] = hostCellularCounters{ifIndex: link.Index, rx: rx, tx: tx, deviceIDs: ids}
		}
	}
	return counters
}

func (s *hostCellularNetSampler) observe(now time.Time, counters map[string]hostCellularCounters) hostCellularPerf {
	interfaces := slices.AppendSeq(make([]string, 0, len(counters)), maps.Keys(counters))
	slices.Sort(interfaces)
	result := hostCellularPerf{
		Interfaces: interfaces,
		Available:  len(counters) > 0,
		Links:      make([]hostCellularLink, 0, len(counters)),
	}
	// Sum the current kernel byte counts once per interface. Each interface
	// keeps its own sampling baseline for the rate shown on its device card.
	next := make(map[string]hostCellularNetSample, len(counters))
	for _, name := range result.Interfaces {
		counter := counters[name]
		link := s.links[name]
		if link.ifIndex != counter.ifIndex {
			link = hostCellularNetSample{ifIndex: counter.ifIndex}
		}
		link.observe(now, counter.rx, counter.tx, true)
		next[name] = link
		result.RxBytes += counter.rx
		result.TxBytes += counter.tx
		result.Links = append(result.Links, hostCellularLink{
			Interface: name,
			DeviceIDs: counter.deviceIDs,
			RxBytes:   counter.rx,
			TxBytes:   counter.tx,
			RxBps:     link.rxBps,
			TxBps:     link.txBps,
			Available: link.available,
		})
	}
	s.links = next
	return result
}
