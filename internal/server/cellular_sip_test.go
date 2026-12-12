package server

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"vocat/internal/modem"
	"vocat/internal/store"
)

const (
	sipNativeRinging = `+CLCC: 2,1,4,0,0,"+12025550171",145`
	sipNativeActive  = `+CLCC: 2,1,0,0,0,"+12025550171",145`
	sipNativeReplace = `+CLCC: 2,1,4,0,0,"+12025550172",145`
	sipNativeData    = `+CLCC: 1,1,0,1,0,"",129`
)

type cellularSIPStep struct {
	command string
	lines   []string
}

type cellularSIPAudioFixture struct {
	session *cellularSIPPCMFixture
	ctx     context.Context
}

func (*cellularSIPAudioFixture) Validate() error { return nil }

func (audio *cellularSIPAudioFixture) Open(ctx context.Context) (cellularSIPPCM, error) {
	audio.ctx = ctx
	return audio.session, nil
}

type cellularSIPPCMFixture struct {
	closed bool
}

func (*cellularSIPPCMFixture) Codec() string                            { return "PCM" }
func (*cellularSIPPCMFixture) ReadPCM(context.Context) ([]int16, error) { return nil, io.EOF }
func (*cellularSIPPCMFixture) WritePCM([]int16) error                   { return nil }
func (media *cellularSIPPCMFixture) Close() error {
	media.closed = true
	return nil
}

func newCellularSIPFixture(t *testing.T, steps []cellularSIPStep) (*CellularSIPCall, *cellularSIPAudioFixture) {
	t.Helper()
	var commands []string
	server := &Server{
		devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
			index := len(commands)
			commands = append(commands, command)
			if index >= len(steps) || steps[index].command != command {
				t.Errorf("unexpected modem command %q after %v", command, commands[:index])
				return modem.Response{}, errors.New("unexpected AT command")
			}
			return modem.Response{Final: "OK", Lines: steps[index].lines}, nil
		}},
	}
	calls, err := readCellularVoiceCalls(modem.Response{Final: "OK", Lines: []string{sipNativeRinging}})
	if err != nil {
		t.Fatal(err)
	}
	audio := &cellularSIPAudioFixture{session: &cellularSIPPCMFixture{}}
	call := newCellularSIPCall(context.Background(), server, store.Device{ID: "ec20"}, "modem-1", calls[0], audio)
	t.Cleanup(func() {
		_ = call.Close()
		var expected []string
		for _, step := range steps {
			expected = append(expected, step.command)
		}
		if !slices.Equal(commands, expected) {
			t.Errorf("modem commands = %v, want %v", commands, expected)
		}
	})
	return call, audio
}

func TestCellularSIPCallBridgesOnlyOwnedActiveCall(t *testing.T) {
	call, audio := newCellularSIPFixture(t, []cellularSIPStep{
		{"AT+CLCC", []string{sipNativeRinging, sipNativeData}},
		{"AT+CLCC", []string{sipNativeRinging, sipNativeData}},
		{"AT+QPCMV?", []string{"+QPCMV: 0,0"}},
		{"AT+QPCMV=1,2", nil},
		{"AT+QPCMV?", []string{"+QPCMV: 1,2"}},
		{"AT+CLCC", []string{sipNativeRinging, sipNativeData}},
		{"ATA", nil},
		{"AT+CLCC", []string{sipNativeData}},
		{"AT+CLCC", []string{sipNativeActive, sipNativeData}},
		{"AT+CLCC", []string{sipNativeActive, sipNativeData}},
		{"AT+CLCC", []string{sipNativeActive, sipNativeData}},
		{"AT+CLCC", []string{sipNativeActive, sipNativeData}},
		{"ATH", nil},
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if state, err := call.State(ctx); err != nil || state != "ringing" {
		t.Fatalf("pre-answer state = %q, %v", state, err)
	}
	if err := call.Answer(ctx); err != nil {
		t.Fatal(err)
	}
	if cellularMediaOwner.TryLock() {
		cellularMediaOwner.Unlock()
		t.Fatal("browser could steal the native SIP media after answer")
	}
	if state, err := call.State(ctx); err != nil || state != "active" {
		t.Fatalf("post-answer state = %q, %v", state, err)
	}
	lookup, cancelLookup := context.WithCancel(ctx)
	pcm, err := call.CallMedia(lookup)
	cancelLookup()
	if err != nil || pcm != audio.session || audio.ctx.Err() != nil {
		t.Fatalf("session after short lookup finished = %v, %v", pcm, err)
	}
	if err := call.Hangup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := call.Close(); err != nil || !audio.session.closed || audio.ctx.Err() == nil {
		t.Fatalf("PCM close = %v, closed=%v, context=%v", err, audio.session.closed, audio.ctx.Err())
	}
	if !cellularMediaOwner.TryLock() {
		t.Fatal("native SIP media retained its claim after close")
	}
	cellularMediaOwner.Unlock()
}

func TestCellularSIPCallDoesNotAnswerOrHangUpAfterBrowserWon(t *testing.T) {
	call, _ := newCellularSIPFixture(t, []cellularSIPStep{
		{"AT+CLCC", []string{sipNativeActive}},
		{"AT+CLCC", []string{sipNativeActive}},
		{"AT+CLCC", []string{sipNativeActive}},
	})
	ctx := context.Background()
	if state, err := call.State(ctx); err != nil || state == "ringing" {
		t.Fatalf("Web-owned call appeared to be ringing: %q, %v", state, err)
	}
	if err := call.Answer(ctx); !errors.Is(err, errCellularAnswerTarget) {
		t.Fatalf("SIP answer after Web won: %v", err)
	}
	if err := call.Hangup(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCellularSIPCallDoesNotAnswerReusedCLCCIndex(t *testing.T) {
	call, _ := newCellularSIPFixture(t, []cellularSIPStep{
		{"AT+CLCC", []string{sipNativeRinging}},
		{"AT+QPCMV?", []string{"+QPCMV: 1,2"}},
		{"AT+CLCC", []string{sipNativeReplace}},
	})
	if err := call.Answer(context.Background()); !errors.Is(err, errCellularAnswerTarget) {
		t.Fatalf("SIP answer for replacement caller: %v", err)
	}
	if !cellularMediaOwner.TryLock() {
		t.Fatal("failed SIP answer retained native PCM ownership")
	}
	cellularMediaOwner.Unlock()
}

func TestCellularSIPCallDoesNotAnswerWhileNativePCMIsBusy(t *testing.T) {
	call, _ := newCellularSIPFixture(t, []cellularSIPStep{
		{"AT+CLCC", []string{sipNativeRinging}},
	})
	cellularMediaOwner.Lock()
	defer cellularMediaOwner.Unlock()
	if err := call.Answer(context.Background()); err == nil {
		t.Fatal("SIP accepted while another native PCM client was active")
	}
}

func TestCellularSIPCallStopsWhenCallerCancelsBeforeAnswer(t *testing.T) {
	call, _ := newCellularSIPFixture(t, []cellularSIPStep{
		{"AT+CLCC", []string{sipNativeData, sipNativeRinging}},
		{"AT+CLCC", []string{sipNativeData}},
		{"AT+CLCC", []string{sipNativeData}},
	})
	ctx := context.Background()
	if state, err := call.State(ctx); err != nil || state != "ringing" {
		t.Fatalf("initial state = %q, %v", state, err)
	}
	if state, err := call.State(ctx); err != nil || state != "" {
		t.Fatalf("canceled call state = %q, %v", state, err)
	}
	if err := call.Answer(ctx); !errors.Is(err, errCellularAnswerTarget) {
		t.Fatalf("answer on canceled call: %v", err)
	}
}
