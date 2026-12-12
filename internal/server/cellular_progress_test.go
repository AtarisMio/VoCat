package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"vocat/internal/modem"
)

func TestProgressOnlyLogsChangesAndExcludesNumbers(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	var p cellularProgress
	p.disconnected(log, "a")
	for _, st := range []string{"", "2", "2", "3", "0", "0", "", "", "2"} {
		lines := []string{`+CLCC: 1,0,0,1,0,"",129`}
		if st != "" {
			lines = append(lines, `+CLCC: 2,0,`+st+`,0,0,"23456789",129`)
		}
		p.observe(log, "a", modem.Response{Final: "OK", Lines: lines})
	}
	p.disconnected(log, "a")
	p.disconnected(log, "a")
	out := buf.String()
	if strings.Contains(out, "23456789") || strings.Count(out, "call.cellular_state") != 6 {
		t.Fatal("progress included a number or missed a transition")
	}
	for _, label := range []string{"dialing", "alerting", "active", "ended", "device_missing"} {
		if !strings.Contains(out, label) {
			t.Errorf("missing %s", label)
		}
	}
}
