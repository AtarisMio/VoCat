package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"vocat/internal/modem"
	"vocat/internal/store"
)

type finiteCallMedia struct {
	auditAuthCallMedia
	remaining int
}

func (m *finiteCallMedia) ReadPCM(context.Context) ([]int16, error) {
	if m.remaining == 0 {
		return nil, io.EOF
	}
	m.remaining--
	return []int16{123, -456}, nil
}

func TestCallDownlinkCountsOnlySuccessfulWrites(t *testing.T) {
	for _, tc := range []struct {
		writable int
		stage    string
	}{{0, "socket_write_failed"}, {1, "socket_write_failed"}, {2, "closed"}} {
		sent := 0
		count, stage := sendCallDownlink(context.Background(), &finiteCallMedia{remaining: 2}, func(payload []byte) error {
			if sent >= tc.writable {
				return errors.New("private details")
			}
			sent++
			return nil
		})
		if count != tc.writable || stage != tc.stage {
			t.Fatalf("got %d frames with stage %q, want %d, %q", count, stage, tc.writable, tc.stage)
		}
	}
}

func TestCellularMediaFailureLogsStageOnly(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	req := httptest.NewRequest(http.MethodGet, "/calls/media?call_id=private-call", nil)
	req.Header.Set("Authorization", "private-token")
	w := httptest.NewRecorder()
	s.handleCallMedia(w, req, store.Device{ID: "modem-a"})
	if w.Code != http.StatusConflict {
		t.Fatalf("unbound device returned %d", w.Code)
	}
	line := logs.String()
	if !strings.Contains(line, `"event":"call.cellular_media"`) || !strings.Contains(line, `"device_id":"modem-a"`) ||
		!strings.Contains(line, `"stage":"binding_failed"`) || strings.Contains(line, "private") || strings.Contains(line, "error") {
		t.Fatalf("missing or unsafe cellular media diagnostics: %q", line)
	}
}

func TestCellularVoiceCallForMediaUsesExactCLCCIdentity(t *testing.T) {
	data := `+CLCC: 1,1,0,1,0,"",129`
	active := `+CLCC: 2,0,0,0,0,"+15550123",145`
	dialing := `+CLCC: 2,0,2,0,0,"10086",129`
	waiting := `+CLCC: 3,1,5,0,0,"+15550456",145`
	tests := []struct {
		name   string
		callID string
		lines  []string
		want   bool
	}{
		{"matching active voice", "2", []string{data, active}, true},
		{"exclude data", "1", []string{data, active}, false},
		{"call id must match", "3", []string{data, active}, false},
		{"answered incoming", "2", []string{`+CLCC: 2,1,0,0,0`}, true},
		{"outgoing dialing", "2", []string{data, dialing}, true},
		{"outgoing alerting", "2", []string{data, `+CLCC: 2,0,3,0,0,"10000",129`}, true},
		{"wrong dialing index", "1", []string{data, dialing}, false},
		{"missing dialed number", "2", []string{`+CLCC: 2,0,2,0,0`}, false},
		{"blank dialed number", "2", []string{`+CLCC: 2,0,3,0,0," ",129`}, false},
		{"incoming dialing", "2", []string{`+CLCC: 2,1,2,0,0,"10086",129`}, false},
		{"incoming alerting", "2", []string{`+CLCC: 2,1,3,0,0,"10086",129`}, false},
		{"incoming ringing", "2", []string{`+CLCC: 2,1,4,0,0,"10086",129`}, false},
		{"incoming waiting", "3", []string{waiting}, false},
		{"outgoing held", "2", []string{`+CLCC: 2,0,1,0,0,"10086",129`}, false},
		{"dialing conference", "2", []string{`+CLCC: 2,0,2,0,1,"10086",129`}, false},
		{"dialing plus waiting", "2", []string{dialing, waiting}, false},
		{"active plus waiting", "2", []string{active, waiting}, false},
		{"reject shared audio", "2", []string{active, `+CLCC: 3,1,0,0,0,"+15550456",145`}, false},
		{"reject conference", "2", []string{`+CLCC: 2,0,0,0,1,"+15550123",145`}, false},
		{"reject malformed status", "2", []string{`+CLCC: 2,0,garbage,0,0,"+15550123",145`}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			call, err := cellularVoiceCallForMedia(modem.Response{Final: "OK", Lines: test.lines}, test.callID)
			if (err == nil) != test.want {
				t.Fatalf("cellularVoiceCallForMedia() = %#v, %v", call, err)
			}
		})
	}
}

func TestCellularMediaEarlyAudioBlocksMicrophoneUntilConnected(t *testing.T) {
	dialing := `+CLCC: 2,0,2,0,0,"10086",129`
	alerting := `+CLCC: 2,0,3,0,0,"10086",129`
	active := `+CLCC: 2,0,0,0,0,"10086",129`
	for _, steps := range [][]string{{dialing, alerting, alerting, active, active}, {active}} {
		binding := &cellularMediaBinding{call: cellularVoiceCall{index: "2", state: 2, number: "10086", numberType: "129"}}
		media := &auditAuthCallMedia{written: make(chan []int16, 1)}
		for _, line := range steps {
			if !binding.confirm(modem.Response{Final: "OK", Lines: []string{line}}) {
				t.Fatalf("lost media on %q", line)
			}
			if err := writeCallMediaPayload(media, binding, []byte{0x34, 0x12, 0xff, 0xff}); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-media.written:
				if line != active || !slices.Equal(got, []int16{0x1234, -1}) {
					t.Fatalf("unexpected microphone samples %v on %q", got, line)
				}
			default:
				if line == active {
					t.Fatal("no microphone samples after answer")
				}
			}
		}
		if binding.confirm(modem.Response{Final: "OK", Lines: []string{dialing}}) || binding.uplinkEnabled.Load() {
			t.Fatal("media stayed enabled for a new call at the same index")
		}
	}
}

func TestCellularMediaEarlyAudioRejectsChangedCall(t *testing.T) {
	for _, lines := range [][]string{
		nil,
		{`+CLCC: 2,0,2,0,0,"10000",129`}, // Alerting cannot regress to dialing.
		{`+CLCC: 2,0,0,0,0,"10086",129`},
		{`+CLCC: 2,0,0,0,0,"10000",145`},
		{`+CLCC: 2,1,0,0,0,"10000",129`},
		{`+CLCC: 1,0,0,0,0,"10000",129`},
		{`+CLCC: 2,0,0,0,1,"10000",129`},
		{`+CLCC: 2,0,0,0,0,"10000",129`, `+CLCC: 3,1,1,0,0,"10086",129`},
	} {
		binding := &cellularMediaBinding{call: cellularVoiceCall{index: "2", state: 3, number: "10000", numberType: "129"}}
		if binding.confirm(modem.Response{Final: "OK", Lines: lines}) || binding.uplinkEnabled.Load() {
			t.Fatalf("continued media after call changed to %v", lines)
		}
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
