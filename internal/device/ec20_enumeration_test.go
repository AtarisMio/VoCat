package device

import (
	"context"
	"testing"

	"vocat/internal/modem"
)

func TestEC20ReplugDiscardsIMEIAndRejectsOldRefresh(t *testing.T) {
	manager, id := newStartedTestManager(t, nil)
	state, err := manager.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	discover := func(candidate modem.Candidate) {
		manager.discoverer = staticDiscoverer{candidates: []modem.Candidate{candidate}}
		if _, err := manager.Discover(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	old := manager.candidateFor(state)
	old.ATPort.EC20USB = "1-3.1"
	old.USBGeneration = "1:7"
	old.NetworkInterface = "wwan0"
	discover(old)
	snapshot := &Snapshot{IMEI: "000000000000001", Responsive: true}
	if !manager.commitResult(id, state, snapshot, nil, &old) {
		t.Fatal("initial snapshot rejected")
	}
	discover(old)
	if state.snapshot == nil {
		t.Fatal("lost snapshot on unchanged endpoint")
	}
	current := old
	current.USBGeneration = "1:14"
	discover(current)
	if state.snapshot != nil || manager.commitResult(id, state, snapshot, nil, &old) {
		t.Fatal("old SIM identity survived re-enumeration")
	}
	if !manager.commitResult(id, state, snapshot, nil, &current) {
		t.Fatal("new snapshot rejected")
	}
	current.NetworkInterface = "wwan2"
	discover(current)
	if state.snapshot != nil {
		t.Fatal("network reassignment retained stale identity")
	}
}
