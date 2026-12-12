package server

import (
	"testing"

	"vocat/internal/modem"
)

func TestActiveCellularVoiceCallUsesExactCLCCIdentity(t *testing.T) {
	data := `+CLCC: 1,1,0,1,0,"",129`
	active := `+CLCC: 2,0,0,0,0,"+15550123",145`
	tests := []struct {
		name   string
		callID string
		lines  []string
		want   bool
	}{
		{"matching active voice", "2", []string{data, active}, true},
		{"exclude data", "1", []string{data, active}, false},
		{"call id must match", "3", []string{data, active}, false},
		{"not connected", "2", []string{data, `+CLCC: 2,0,3,0,0,"+15550123",145`}, false},
		{"reject shared audio", "2", []string{active, `+CLCC: 3,1,0,0,0,"+15550456",145`}, false},
		{"reject conference", "2", []string{`+CLCC: 2,0,0,0,1,"+15550123",145`}, false},
		{"reject malformed status", "2", []string{`+CLCC: 2,0,garbage,0,0,"+15550123",145`}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			call, err := activeCellularVoiceCall(modem.Response{Final: "OK", Lines: test.lines}, test.callID)
			if (err == nil) != test.want {
				t.Fatalf("activeCellularVoiceCall() = %#v, %v", call, err)
			}
		})
	}
}

func TestReadCellularVoiceCallsIgnoresDataAndDetectsRinging(t *testing.T) {
	data := `+CLCC: 1,1,0,1,0,"",129`
	for _, tc := range []struct {
		lines []string
		voice bool
	}{
		{[]string{data}, false},
		{[]string{data, `+CLCC: 2,1,4,0,0,"+15550123",145`}, true},
	} {
		calls, err := readCellularVoiceCalls(modem.Response{Final: "OK", Lines: tc.lines})
		voice := len(calls) > 0
		if err != nil || voice != tc.voice {
			t.Fatalf("readCellularVoiceCalls(%v) = %v, %v", tc.lines, calls, err)
		}
	}
}
