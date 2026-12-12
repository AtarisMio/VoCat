package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

func TestParseCLCC(t *testing.T) {
	calls := parseCLCC(modem.Response{Lines: []string{
		`+CLCC: 1,1,4,0,0,"+447700900000",145`,
		`+CLCC: 2,0,0,0,0,"12345",129`,
	}})
	if len(calls) != 2 || calls[0]["number"] != "+447700900000" || calls[1]["state"] != 0 {
		t.Fatalf("parseCLCC = %#v", calls)
	}
}

func TestValidDialNumber(t *testing.T) {
	for _, value := range []string{"+447700900000", "12345", "*100#"} {
		if !validDialNumber(value) {
			t.Errorf("validDialNumber(%q) = false", value)
		}
	}
	for _, value := range []string{"", "+", "12;ATH", "12 34", "abc"} {
		if validDialNumber(value) {
			t.Errorf("validDialNumber(%q) = true", value)
		}
	}
}

func TestCallTransportRequiresIMSReady(t *testing.T) {
	controller := &fakeVoWiFiController{state: vowifi.State{Enabled: true}}
	server := &Server{vowifi: controller}
	if got := server.callTransport("ec20"); got != "cellular" {
		t.Fatalf("callTransport before IMS registration = %q, want cellular", got)
	}
	controller.state.IMSReady = true
	if got := server.callTransport("ec20"); got != "vowifi" {
		t.Fatalf("callTransport with IMS ready = %q, want vowifi", got)
	}
}

func TestResolveVoWiFiCallIDIgnoresTerminalCalls(t *testing.T) {
	controller := &fakeCallController{calls: []vowifi.Call{
		{ID: "failed", State: "failed"},
		{ID: "active", State: "active"},
	}}
	got, err := resolveVoWiFiCallID(controller, "ec20", "", "")
	if err != nil || got != "active" {
		t.Fatalf("resolveVoWiFiCallID() = %q, %v; want active", got, err)
	}
}

func TestCallsReportsBrowserAudioCapabilityWithoutAnActiveCall(t *testing.T) {
	ims := &callAPIIMSController{fakeVoWiFiController: fakeVoWiFiController{state: vowifi.State{IMSReady: true}}}
	cases := []struct {
		name      string
		vowifi    VoWiFiController
		transport string
		available bool
	}{
		{name: "cellular without a configured audio device", transport: "cellular"},
		{name: "IMS controller without PCM", vowifi: ims, transport: "vowifi"},
		{name: "IMS with PCM", vowifi: &callAPIMediaController{ims}, transport: "vowifi", available: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := &Server{
				vowifi: tc.vowifi,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					if command != "AT+CLCC" {
						t.Fatalf("unexpected modem command %q", command)
					}
					return modem.Response{Final: "OK"}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/api/devices/ec20/calls", nil)
			server.handleCalls(recorder, request, store.Device{ID: "ec20"}, "modem-1")
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("call state may be cached: Cache-Control = %q", got)
			}
			var response struct {
				Data struct {
					Transport             string            `json:"transport"`
					BrowserAudioAvailable *bool             `json:"browser_audio_available"`
					Calls                 []json.RawMessage `json:"calls"`
				} `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusOK || response.Data.Transport != tc.transport ||
				response.Data.BrowserAudioAvailable == nil || *response.Data.BrowserAudioAvailable != tc.available ||
				response.Data.Calls == nil || len(response.Data.Calls) != 0 {
				t.Fatalf("GET calls = %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestDialRejectsUnavailableTransportOrAudioBeforeAnyCall(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		ims     bool
		want    int
		errCode string
	}{
		{"IMS fallback", `{"number":"+447700900000","transport":"vowifi"}`, false, 409, "call_transport_changed"},
		{"cellular pin when IMS is ready", `{"number":"+447700900000","transport":"cellular"}`, true, 409, "call_transport_changed"},
		{"invalid transport", `{"number":"+447700900000","transport":"anything"}`, false, 400, "invalid_call_transport"},
		{"cellular without audio", `{"number":"+447700900000","transport":"cellular","require_browser_audio":true}`, false, 409, "call_media_unavailable"},
		{"IMS without media", `{"number":"+447700900000","transport":"vowifi","require_browser_audio":true}`, true, 409, "call_media_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var commands []string
			ims := &callAPIIMSController{fakeVoWiFiController: fakeVoWiFiController{state: vowifi.State{IMSReady: tc.ims}}}
			server := &Server{
				vowifi:              ims,
				maxRequestBodyBytes: 4096,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					commands = append(commands, command)
					return modem.Response{Final: "OK"}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/devices/ec20/calls/dial", strings.NewReader(tc.body))
			server.handleCallAction(recorder, request, store.Device{ID: "ec20"}, "modem-1", "dial")
			var response errorEnvelope
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != tc.want || response.Error.Code != tc.errCode {
				t.Errorf("dial = %d %s, want %d %s", recorder.Code, recorder.Body.String(), tc.want, tc.errCode)
			}
			if len(commands) != 0 || ims.dialed != "" {
				t.Errorf("rejected call invoked modem commands %v or dialed IMS number %q", commands, ims.dialed)
			}
		})
	}
}

func TestDialAcceptsPinnedIMSWithMediaAndLegacyCellular(t *testing.T) {
	cases := []struct {
		name string
		body string
		ims  bool
	}{
		{"pinned IMS with browser audio", `{"number":"+447700900000","transport":"vowifi","require_browser_audio":true}`, true},
		{"legacy cellular", `{"number":"+447700900000","duration_seconds":0}`, false},
		{"pinned cellular signaling only", `{"number":"+447700900000","transport":"cellular"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var commands []string
			ims := &callAPIIMSController{fakeVoWiFiController: fakeVoWiFiController{state: vowifi.State{IMSReady: tc.ims}}}
			server := &Server{
				vowifi:              &callAPIMediaController{ims},
				maxRequestBodyBytes: 4096,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					commands = append(commands, command)
					return modem.Response{Final: "OK"}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/devices/ec20/calls/dial", strings.NewReader(tc.body))
			server.handleCallAction(recorder, request, store.Device{ID: "ec20"}, "modem-1", "dial")
			if recorder.Code != http.StatusAccepted {
				t.Fatalf("dial = %d %s, want 202", recorder.Code, recorder.Body.String())
			}
			if tc.ims {
				if ims.dialed != "+447700900000" || len(commands) != 0 {
					t.Fatalf("IMS dial = %q, modem commands = %v", ims.dialed, commands)
				}
			} else if len(commands) != 1 || commands[0] != "ATD+447700900000;" || ims.dialed != "" {
				t.Fatalf("cellular commands = %v, IMS dial = %q", commands, ims.dialed)
			}
		})
	}
}

func TestAnswerAndHangupNeverFallBackFromPinnedIMS(t *testing.T) {
	for _, action := range []string{"answer", "hangup"} {
		t.Run(action, func(t *testing.T) {
			server := &Server{
				maxRequestBodyBytes: 4096,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					t.Fatalf("pinned IMS action reached modem AT command %q", command)
					return modem.Response{}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/devices/ec20/calls/"+action,
				strings.NewReader(`{"call_id":"old-ims-call","transport":"vowifi"}`))
			server.handleCallAction(recorder, request, store.Device{ID: "ec20"}, "modem-1", action)
			var response errorEnvelope
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusConflict || response.Error.Code != "call_transport_changed" {
				t.Fatalf("%s = %d %s, want the call transport conflict", action, recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestPinnedCellularHangupRequiresTheOnlyVoiceCallToMatch(t *testing.T) {
	const dataCall = `+CLCC: 1,1,0,1,0,"",129`
	const dialingVoice = `+CLCC: 2,0,2,0,0,"+447700900000",145`
	const otherVoice = `+CLCC: 3,1,4,0,0,"+12025550171",145`
	cases := []struct {
		name         string
		lines        []string
		wantStatus   int
		wantCommands string
	}{
		{"data context only", []string{dataCall}, http.StatusConflict, "AT+CLCC"},
		{"other voice call", []string{dataCall, otherVoice}, http.StatusConflict, "AT+CLCC"},
		{"another voice call alongside the target", []string{dialingVoice, otherVoice}, http.StatusConflict, "AT+CLCC"},
		{"target dialing alongside data context", []string{dataCall, dialingVoice}, http.StatusAccepted, "AT+CLCC,ATH"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var commands []string
			server := &Server{
				maxRequestBodyBytes: 4096,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					commands = append(commands, command)
					if command == "AT+CLCC" {
						return modem.Response{Final: "OK", Lines: tc.lines}, nil
					}
					return modem.Response{Final: "OK"}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/devices/ec20/calls/hangup",
				strings.NewReader(`{"call_id":"2","transport":"cellular"}`))
			server.handleCallAction(recorder, request, store.Device{ID: "ec20"}, "modem-1", "hangup")
			if recorder.Code != tc.wantStatus || strings.Join(commands, ",") != tc.wantCommands {
				t.Fatalf("hangup = %d %s with modem commands %v, want %d and %s", recorder.Code,
					recorder.Body.String(), commands, tc.wantStatus, tc.wantCommands)
			}
		})
	}
}

type callAPIIMSController struct {
	fakeVoWiFiController
	fakeCallController
	dialed string
}

func (controller *callAPIIMSController) DialCall(_ context.Context, _, number string) (vowifi.Call, error) {
	controller.dialed = number
	return vowifi.Call{ID: "call-1", State: "dialing"}, nil
}

type callAPIMediaController struct{ *callAPIIMSController }

func (*callAPIMediaController) CallMedia(context.Context, string, string) (vowifi.CallMedia, error) {
	return nil, nil
}

type fakeCallController struct {
	calls []vowifi.Call
}

func (controller *fakeCallController) Calls(string) ([]vowifi.Call, error) {
	return controller.calls, nil
}

func (*fakeCallController) DialCall(context.Context, string, string) (vowifi.Call, error) {
	return vowifi.Call{}, nil
}

func (*fakeCallController) AnswerCall(context.Context, string, string) (vowifi.Call, error) {
	return vowifi.Call{}, nil
}

func (*fakeCallController) HangupCall(context.Context, string, string) error { return nil }

func TestNativeAnswerRequiresTheOnlyRingingVoiceCallToMatch(t *testing.T) {
	const data = `+CLCC: 1,1,0,1,0,"",129`
	const ringing = `+CLCC: 2,1,4,0,0,"+447700900000",145`
	const other = `+CLCC: 3,0,0,0,0,"+12025550171",145`
	cases := []struct {
		name, body    string
		first, second []string
		code          int
		steps, callID string
	}{
		{"legacy answer", `{}`, nil, nil, http.StatusAccepted, "ATA", ""},
		{"correct call alongside data", `{"call_id":"2","transport":"cellular"}`, []string{data, ringing}, []string{data, ringing}, http.StatusAccepted, "AT+CLCC,AT+CLCC,ATA", "2"},
		{"wrong call", `{"call_id":"3"}`, []string{data, ringing}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"call waiting", `{"call_id":"2"}`, []string{`+CLCC: 2,1,5,0,0,"+447700900000",145`}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"active call", `{"call_id":"2"}`, []string{`+CLCC: 2,1,0,0,0,"+447700900000",145`}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"outgoing alerting", `{"call_id":"2"}`, []string{`+CLCC: 2,0,3,0,0,"+447700900000",145`}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"conference", `{"call_id":"2"}`, []string{`+CLCC: 2,1,4,0,1,"+447700900000",145`}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"another voice call", `{"call_id":"2"}`, []string{ringing, other}, nil, http.StatusConflict, "AT+CLCC", ""},
		{"caller changed", `{"call_id":"2"}`, []string{ringing}, []string{`+CLCC: 2,1,4,0,0,"+12025550172",145`}, http.StatusConflict, "AT+CLCC,AT+CLCC", ""},
		{"caller canceled", `{"call_id":"2"}`, []string{ringing}, []string{data}, http.StatusConflict, "AT+CLCC,AT+CLCC", ""},
		{"browser audio unavailable", `{"call_id":"2","require_browser_audio":true}`, []string{ringing}, nil, http.StatusConflict, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var commands []string
			queries := 0
			server := &Server{
				maxRequestBodyBytes: 4096,
				devices: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					commands = append(commands, command)
					if command == "AT+CLCC" {
						queries++
						if queries == 1 {
							return modem.Response{Final: "OK", Lines: tc.first}, nil
						}
						return modem.Response{Final: "OK", Lines: tc.second}, nil
					}
					return modem.Response{Final: "OK"}, nil
				}},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/devices/ec20/calls/answer", strings.NewReader(tc.body))
			server.handleCallAction(recorder, request, store.Device{ID: "ec20"}, "modem-1", "answer")
			if recorder.Code != tc.code || strings.Join(commands, ",") != tc.steps {
				t.Fatalf("answer = %d %s with AT commands %v, want %d and %s", recorder.Code, recorder.Body.String(), commands, tc.code, tc.steps)
			}
			if tc.code == http.StatusAccepted {
				var response struct {
					Data struct {
						CallID string `json:"call_id"`
					}
				}
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Data.CallID != tc.callID {
					t.Fatalf("answer call_id = %q, %v; want %q", response.Data.CallID, err, tc.callID)
				}
			}
		})
	}
}
