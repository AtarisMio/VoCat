package server

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
)

func TestHostCellularInterfacesUsesDiscoveredLinksOnce(t *testing.T) {
	devices := []device.Device{
		{ID: "modem-a", Discovered: true, Candidate: modem.Candidate{NetworkInterface: "wwan0"}},
		{ID: "modem-b", Discovered: true, Candidate: modem.Candidate{NetworkInterface: "wwan1"}},
		{ID: "modem-alias", Discovered: true, Candidate: modem.Candidate{NetworkInterface: "wwan0"}},
		{ID: "modem-offline", Discovered: false, Candidate: modem.Candidate{NetworkInterface: "wwan2"}},
		{Discovered: true},
	}
	want := map[string][]string{"wwan0": {"modem-a", "modem-alias"}, "wwan1": {"modem-b"}}
	if got := hostCellularInterfaces(devices); !reflect.DeepEqual(got, want) {
		t.Fatalf("interfaces = %v, want %v", got, want)
	}
}

func TestHostCellularNetSamplerTracksLinksIndependently(t *testing.T) {
	var sampler hostCellularNetSampler
	start := time.Unix(10, 0)
	type expectedRate struct {
		iface     string
		rx, tx    float64
		available bool
	}
	for _, step := range []struct {
		name           string
		counters       map[string]hostCellularCounters
		wantRx, wantTx uint64
		wantRates      []expectedRate
	}{
		{
			name: "report byte totals immediately while learning each rate",
			counters: map[string]hostCellularCounters{
				"wwan0": {ifIndex: 42, rx: 100_000, tx: 300_000, deviceIDs: []string{"modem-a", "alias-a"}},
				"wwan1": {ifIndex: 67, rx: 1_000_000, tx: 2_000_000, deviceIDs: []string{"modem-b"}},
			},
			wantRx: 1_100_000, wantTx: 2_300_000,
			wantRates: []expectedRate{{"wwan0", 0, 0, false}, {"wwan1", 0, 0, false}},
		},
		{
			name: "sum the bytes while reporting each modem's own rate",
			counters: map[string]hostCellularCounters{
				"wwan0": {ifIndex: 42, rx: 108_000, tx: 302_000, deviceIDs: []string{"modem-a"}},
				"wwan1": {ifIndex: 67, rx: 1_004_000, tx: 2_016_000, deviceIDs: []string{"modem-b"}},
			},
			wantRx: 1_112_000, wantTx: 2_318_000,
			wantRates: []expectedRate{{"wwan0", 4000, 1000, true}, {"wwan1", 2000, 8000, true}},
		},
		{
			name:     "unplug one modem without disrupting the other",
			counters: map[string]hostCellularCounters{"wwan1": {ifIndex: 67, rx: 1_008_000, tx: 2_022_000}},
			wantRx:   1_008_000, wantTx: 2_022_000,
			wantRates: []expectedRate{{"wwan1", 2000, 3000, true}},
		},
		{
			name:     "a recycled interface name uses its new hardware ID and rate baseline",
			counters: map[string]hostCellularCounters{"wwan1": {ifIndex: 81, rx: 3_000_000, tx: 4_000_000, deviceIDs: []string{"modem-new"}}},
			wantRx:   3_000_000, wantTx: 4_000_000,
			wantRates: []expectedRate{{"wwan1", 0, 0, false}},
		},
		{
			name:     "present but idle link reports zero",
			counters: map[string]hostCellularCounters{"wwan1": {ifIndex: 81, rx: 3_000_000, tx: 4_000_000}},
			wantRx:   3_000_000, wantTx: 4_000_000,
			wantRates: []expectedRate{{"wwan1", 0, 0, true}},
		},
		{
			name: "no links",
		},
	} {
		got := sampler.observe(start, step.counters)
		start = start.Add(2 * time.Second)
		if got.Available != (len(step.wantRates) != 0) || got.RxBytes != step.wantRx || got.TxBytes != step.wantTx {
			t.Errorf("%s: aggregate RX/TX = %d/%d (available %t), want %d/%d", step.name, got.RxBytes, got.TxBytes, got.Available, step.wantRx, step.wantTx)
		}
		if len(got.Links) != len(step.wantRates) {
			t.Errorf("%s: got %d links, want %d", step.name, len(got.Links), len(step.wantRates))
			continue
		}
		for i, rate := range step.wantRates {
			counters := step.counters[rate.iface]
			link := got.Links[i]
			if link.Interface != rate.iface || link.RxBps != rate.rx || link.TxBps != rate.tx || link.Available != rate.available ||
				link.RxBytes != counters.rx || link.TxBytes != counters.tx || !slices.Equal(link.DeviceIDs, counters.deviceIDs) {
				t.Errorf("%s: wrong statistics for %s: %+v", step.name, rate.iface, link)
			}
		}
	}
}
