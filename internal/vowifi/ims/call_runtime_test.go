package ims

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vocat/internal/vowifi"
)

func testInitialCallRequest(t *testing.T, method string) *sipRequest {
	t.Helper()
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		method + " sip:user@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-test-call",
		"From: <tel:+447700900001>;tag=remote",
		"To: <sip:user@example.test>",
		"Call-ID: transaction-test@example.test",
		"CSeq: 1 " + method,
		"Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse %s: %v", method, err)
	}
	return packet.Request
}

func TestIncomingOfferReportsSelectedCodecWhileRinging(t *testing.T) {
	cases := []struct {
		name       string
		formats    string
		attributes string
		codec      string
		payload    string
		rate       int
	}{
		{"PCMA after AMR-WB", "104 8 0", "a=rtpmap:104 AMR-WB/16000\r\n", "PCMA", "8", 8000},
		{"dynamic PCMU after unknown", "111 118 8", "a=rtpmap:118 PCMU/8000\r\n", "PCMU", "118", 8000},
		{"no G711 in offer", "104 102", "a=rtpmap:104 AMR-WB/16000\r\na=rtpmap:102 AMR/8000\r\n", "AMR-WB", "104", 16000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invite := testInitialCallRequest(t, "INVITE")
			invite.Body = []byte("v=0\r\nc=IN IP4 192.0.2.10\r\nm=audio 4994 RTP/AVP " + tc.formats + "\r\n" + tc.attributes)
			id := invite.value("Call-ID")
			session := &Session{fromTag: "local", calls: make(map[string]*imsCall)}
			var response []byte
			session.handleCallRequest(invite, func(data []byte) error {
				response = bytes.Clone(data)
				return nil
			})
			t.Cleanup(func() { session.finishCall(id, "ended", 0, "") })
			if calls := session.Calls(); len(calls) != 1 || calls[0].State != "ringing" || calls[0].Codec != tc.codec || calls[0].MediaReady {
				t.Fatalf("ringing call = %#v, want codec %s and media unavailable before answer", calls, tc.codec)
			}
			if _, err := session.AnswerCall(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			rtpmap := fmt.Sprintf("a=rtpmap:%s %s/%d\r\n", tc.payload, tc.codec, tc.rate)
			if !bytes.Contains(response, []byte(rtpmap)) {
				t.Fatalf("answer SDP = %q, want %q", response, rtpmap)
			}
		})
	}
}

func TestIncomingInviteRetransmissionsReplayResponses(t *testing.T) {
	invite := testInitialCallRequest(t, "INVITE")
	id := invite.value("Call-ID")
	incoming := make(chan ReceivedCall, 4)
	session := &Session{
		fromTag: "local", calls: make(map[string]*imsCall),
		provider: &Provider{config: Config{OnIncomingCall: func(_ context.Context, event ReceivedCall) error {
			incoming <- event
			return nil
		}}},
	}
	var responses [][]byte
	respond := func(data []byte) error {
		responses = append(responses, bytes.Clone(data))
		return nil
	}

	session.handleCallRequest(invite, respond)
	firstCall := session.Calls()[0]
	t.Cleanup(func() { session.finishCall(id, "ended", 0, "") })
	session.handleCallRequest(invite, respond)
	if calls := session.Calls(); len(calls) != 1 || !calls[0].StartedAt.Equal(firstCall.StartedAt) {
		t.Fatalf("retransmitted INVITE recreated ringing call: %#v", calls)
	}
	if len(responses) != 2 || !bytes.Equal(responses[0], responses[1]) {
		t.Fatalf("retransmission did not replay ringing response: %q", responses)
	}

	if _, err := session.AnswerCall(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	session.handleCallRequest(invite, respond)
	if len(responses) != 4 || !bytes.Equal(responses[2], responses[3]) {
		t.Fatalf("retransmission did not replay the final offer: %q", responses[2:])
	}
	select {
	case event := <-incoming:
		if event.CallID != id {
			t.Fatalf("callback call ID = %q", event.CallID)
		}
	case <-time.After(time.Second):
		t.Fatal("incoming callback was not delivered")
	}
	select {
	case event := <-incoming:
		t.Fatalf("retransmission published another incoming event: %#v", event)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestIncomingInviteRetransmissionAfterCancelReplays487(t *testing.T) {
	invite := testInitialCallRequest(t, "INVITE")
	cancel := testInitialCallRequest(t, "CANCEL")
	session := &Session{fromTag: "local", calls: make(map[string]*imsCall)}
	var inviteResponse []byte
	respond := func(data []byte) error {
		inviteResponse = bytes.Clone(data)
		return nil
	}
	session.handleCallRequest(invite, respond)
	t.Cleanup(func() { session.finishCall(invite.value("Call-ID"), "ended", 0, "") })
	session.handleCallRequest(cancel, func([]byte) error { return nil })
	if !bytes.HasPrefix(inviteResponse, []byte("SIP/2.0 487 ")) {
		t.Fatalf("ending INVITE after CANCEL = %q", inviteResponse)
	}
	final := inviteResponse
	session.handleCallRequest(invite, respond)
	if !bytes.Equal(inviteResponse, final) {
		t.Fatalf("retransmission after CANCEL = %q, want %q", inviteResponse, final)
	}
	if calls := session.Calls(); len(calls) != 1 || calls[0].State != "ended" {
		t.Fatalf("retransmission revived call: %#v", calls)
	}
}

func TestIncomingCancelWinsWhenAnswerArrivesDuringItsResponse(t *testing.T) {
	invite := testInitialCallRequest(t, "INVITE")
	cancel := testInitialCallRequest(t, "CANCEL")
	id := invite.value("Call-ID")
	session := &Session{fromTag: "local", calls: make(map[string]*imsCall)}
	inviteStatuses := make(chan int, 4)
	session.handleCallRequest(invite, func(data []byte) error {
		response, err := parseSIPResponse(data)
		if err != nil {
			return err
		}
		inviteStatuses <- response.StatusCode
		return nil
	})
	t.Cleanup(func() { session.finishCall(id, "ended", 0, "") })
	<-inviteStatuses

	cancelResponseStarted := make(chan struct{})
	releaseCancel := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		session.handleCallRequest(cancel, func([]byte) error {
			close(cancelResponseStarted)
			<-releaseCancel
			return nil
		})
	}()
	select {
	case <-cancelResponseStarted:
	case <-time.After(time.Second):
		close(releaseCancel)
		t.Fatal("CANCEL did not respond")
	}

	answerResult := make(chan error, 1)
	go func() {
		_, err := session.AnswerCall(context.Background(), id)
		answerResult <- err
	}()

	var answerErr error
	select {
	case answerErr = <-answerResult:
		close(releaseCancel)
	case <-time.After(50 * time.Millisecond):
		close(releaseCancel)
		select {
		case answerErr = <-answerResult:
		case <-time.After(time.Second):
			t.Fatal("answer did not return after CANCEL")
		}
	}
	select {
	case <-cancelDone:
	case <-time.After(time.Second):
		t.Fatal("CANCEL handler did not return")
	}
	if !errors.Is(answerErr, ErrCallState) {
		t.Fatalf("answer during CANCEL error = %v, want ErrCallState", answerErr)
	}
	select {
	case status := <-inviteStatuses:
		if status != 487 || len(inviteStatuses) != 0 {
			t.Fatalf("INVITE emitted conflicting final responses, first status %d", status)
		}
	default:
		t.Fatal("CANCEL did not send a final response to INVITE")
	}
	if calls := session.Calls(); len(calls) != 1 || calls[0].State != "ended" || calls[0].AnsweredAt != nil {
		t.Fatalf("cancelled call = %#v", calls)
	}
}

func TestIncomingCancelDoesNotEndAnAnsweredCall(t *testing.T) {
	invite := testInitialCallRequest(t, "INVITE")
	cancel := testInitialCallRequest(t, "CANCEL")
	id := invite.value("Call-ID")
	session := &Session{fromTag: "local", calls: make(map[string]*imsCall)}
	var responses [][]byte
	session.handleCallRequest(invite, func(data []byte) error {
		responses = append(responses, bytes.Clone(data))
		return nil
	})
	t.Cleanup(func() { session.finishCall(id, "ended", 0, "") })
	if _, err := session.AnswerCall(context.Background(), id); err != nil {
		t.Fatal(err)
	}

	var cancelResponse []byte
	session.handleCallRequest(cancel, func(data []byte) error {
		cancelResponse = bytes.Clone(data)
		return nil
	})
	if !bytes.HasPrefix(cancelResponse, []byte("SIP/2.0 200 ")) || len(responses) != 2 {
		t.Fatalf("late CANCEL response = %q, INVITE responses = %q", cancelResponse, responses)
	}
	if calls := session.Calls(); len(calls) != 1 || calls[0].State != "active" || calls[0].EndedAt != nil {
		t.Fatalf("late CANCEL ended active call: %#v", calls)
	}
}

func TestIncomingCallCanRingAndAnswerWithMediaOffer(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	session := &Session{
		fromTag: "local-tag", calls: make(map[string]*imsCall), conn: client,
		identity: identitySet{user: "subscriber"}, transport: "udp",
	}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:subscriber@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-incoming",
		"From: <tel:+447700900001>;tag=remote",
		"To: <sip:subscriber@example.test>",
		"Call-ID: incoming-call@example.test",
		"CSeq: 1 INVITE",
		"Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	var responses [][]byte
	session.handleSIPRequest(packet.Request, func(response []byte) error {
		responses = append(responses, append([]byte(nil), response...))
		return nil
	})
	calls := session.Calls()
	if len(calls) != 1 || calls[0].Direction != "incoming" || calls[0].State != "ringing" || calls[0].Number != "+447700900001" {
		t.Fatalf("incoming Calls = %#v", calls)
	}
	if len(responses) != 1 || !strings.HasPrefix(string(responses[0]), "SIP/2.0 180 Ringing") {
		t.Fatalf("ringing response = %q", responses)
	}
	answered, err := session.AnswerCall(context.Background(), calls[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if answered.State != "active" || len(responses) != 2 || !strings.Contains(string(responses[1]), "a=sendrecv") {
		t.Fatalf("answered = %#v, response = %q", answered, responses[1])
	}
	if !strings.Contains(string(responses[1]), "Contact: <sip:subscriber@pipe;transport=udp>") {
		t.Fatalf("answer omitted dialog Contact: %q", responses[1])
	}
}

func TestIncomingCallCanBeRejected(t *testing.T) {
	session := &Session{fromTag: "local-tag", calls: make(map[string]*imsCall)}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:user@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-a",
		"From: <tel:+1>;tag=a", "To: <sip:user@example.test>",
		"Call-ID: reject-call", "CSeq: 1 INVITE", "Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	var response []byte
	session.handleCallRequest(packet.Request, func(value []byte) error { response = append([]byte(nil), value...); return nil })
	if err := session.HangupCall(context.Background(), "reject-call"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(response), "SIP/2.0 486 Busy Here") {
		t.Fatalf("reject response = %q", response)
	}
	calls := session.Calls()
	if len(calls) != 1 || calls[0].State != "ended" || calls[0].EndedAt == nil {
		t.Fatalf("terminal call status = %#v", calls)
	}
}

func TestIncomingCallTriggersOnIncomingCallCallback(t *testing.T) {
	var captured ReceivedCall
	called := make(chan struct{}, 1)
	provider := &Provider{
		config: Config{
			OnIncomingCall: func(_ context.Context, call ReceivedCall) error {
				captured = call
				called <- struct{}{}
				return nil
			},
		},
	}
	session := &Session{
		provider: provider,
		fromTag:  "local-tag",
		calls:    make(map[string]*imsCall),
		request: vowifi.IMSRequest{
			DeviceID: "ec20-test",
			Identity: vowifi.SIMIdentity{IMSI: "123456789012345"},
		},
		identity: identitySet{public: "sip:+447700900123@example.test"},
	}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:user@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-notify",
		"From: <tel:+447700999888>;tag=caller-tag",
		"To: <tel:+447700900123>",
		"Call-ID: notify-call-id",
		"CSeq: 1 INVITE",
		"Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	session.handleCallRequest(packet.Request, func([]byte) error { return nil })

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("OnIncomingCall was not invoked within timeout")
	}

	if captured.DeviceID != "ec20-test" || captured.Caller != "+447700999888" || captured.Called != "+447700900123" || captured.CallID != "notify-call-id" {
		t.Fatalf("captured call = %#v", captured)
	}
}

func TestRejectedOutgoingCallRetainsSIPReason(t *testing.T) {
	session := &Session{calls: make(map[string]*imsCall)}
	call := &imsCall{public: vowifi.Call{ID: "rejected", State: "dialing"}}
	session.calls[call.public.ID] = call
	session.finishCall(call.public.ID, "failed", 484, "Address Incomplete\r\nignored")
	calls := session.Calls()
	if len(calls) != 1 || calls[0].State != "failed" || calls[0].SIPCode != 484 ||
		calls[0].Reason != "Address Incomplete ignored" || calls[0].EndedAt == nil {
		t.Fatalf("rejected call = %#v", calls)
	}
}

func TestCancelledOutgoingInviteDoesNotBecomeFailedOn487(t *testing.T) {
	call := &imsCall{
		public:     vowifi.Call{ID: "cancelled", State: "dialing"},
		callID:     "cancelled",
		responses:  make(chan *sipResponse, 1),
		terminated: true,
	}
	session := &Session{
		calls:          map[string]*imsCall{call.callID: call},
		transactions:   make(map[sipTransactionKey]chan *sipResponse),
		refreshContext: context.Background(),
	}
	key := sipTransactionKey{callID: call.callID, cseq: 1, method: "INVITE"}
	go session.watchOutgoingCall(call, key)
	call.responses <- &sipResponse{StatusCode: 487, Reason: "Request Terminated"}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		calls := session.Calls()
		if len(calls) == 1 && calls[0].EndedAt != nil {
			if calls[0].State != "ended" || calls[0].SIPCode != 487 {
				t.Fatalf("cancelled INVITE = %#v", calls[0])
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("cancelled INVITE did not reach a terminal state")
}

func TestValidCallNumber(t *testing.T) {
	if !validCallNumber("+447700900000") || validCallNumber("12\r\nBYE") {
		t.Fatal("call number validation mismatch")
	}
}

func TestOutgoingLocalNumberUsesIMSPhoneContextAndMMTelHeaders(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	refreshContext, cancelRefresh := context.WithCancel(context.Background())
	defer cancelRefresh()
	session := &Session{
		provider: &Provider{config: Config{
			UserAgent:    "VoCat Test",
			SecurityMode: SecurityDisabled,
		}},
		request: vowifi.IMSRequest{Identity: vowifi.SIMIdentity{
			HomeMCC: "234", HomeMNC: "33", IMSI: "234330000000001", ICCID: "8944300000000000000",
		}},
		identity: identitySet{
			domain: "ims.mnc033.mcc234.3gppnetwork.org",
			public: "sip:234330000000001@ims.mnc033.mcc234.3gppnetwork.org",
			user:   "234330000000001",
		},
		endpoint:       pcscfEndpoint{host: "pcscf.test", port: 5060},
		transport:      "tcp",
		conn:           client,
		fromTag:        "local-tag",
		instanceID:     "urn:uuid:00000000-0000-4000-8000-000000000001",
		cseq:           1,
		transactions:   make(map[sipTransactionKey]chan *sipResponse),
		calls:          make(map[string]*imsCall),
		refreshContext: refreshContext,
		evidence: vowifi.IMSEvidence{
			PAssociatedURI: []string{"<tel:+447700900123>"},
			ServiceRoute:   []string{"<sip:route.ims.test;lr>"},
		},
	}
	wireResult := make(chan string, 1)
	go func() {
		packet, _ := io.ReadAll(peer)
		wireResult <- string(packet)
	}()

	call, err := session.DialCall(context.Background(), "888")
	if err != nil {
		t.Fatal(err)
	}
	session.finishCall(call.ID, "ended", 0, "test complete")
	cancelRefresh()
	_ = client.Close()
	wire := <-wireResult

	for _, expected := range []string{
		"INVITE tel:888;phone-context=ims.mnc033.mcc234.3gppnetwork.org SIP/2.0\r\n",
		"To: <tel:888;phone-context=ims.mnc033.mcc234.3gppnetwork.org>\r\n",
		"From: <sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org>;tag=local-tag\r\n",
		"P-Preferred-Identity: <tel:+447700900123>\r\n",
		"P-Preferred-Service: " + mmtelServiceURN + "\r\n",
		`Accept-Contact: *;+g.3gpp.icsi-ref="` + mmtelFeatureTag + `"` + "\r\n",
		"P-Access-Network-Info: IEEE-802.11;i-wlan-node-id=" + defaultPANIWLANNode + "\r\n",
		"User-Agent: VoCat Test\r\n",
		"Accept: application/sdp\r\n",
	} {
		if !strings.Contains(wire, expected) {
			t.Fatalf("INVITE omitted %q:\n%s", expected, wire)
		}
	}
}

func TestDialogRequestOmitsPAccessNetworkInfoWhenProfileDisablesPANI(t *testing.T) {
	profileDir := t.TempDir()
	profile := `{"version":1,"profiles":[{"id":"test-pani-disabled","match":{"home_plmns":["00101"]},"ims":{"pani_enabled":false}}]}`
	if err := os.WriteFile(filepath.Join(profileDir, "pani-disabled.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyProfileDir := t.TempDir()
	t.Cleanup(func() {
		if err := vowifi.LoadCarrierProfileDirectory(emptyProfileDir); err != nil {
			t.Errorf("clear external carrier profiles: %v", err)
		}
	})
	if err := vowifi.LoadCarrierProfileDirectory(profileDir); err != nil {
		t.Fatal(err)
	}

	identity := vowifi.SIMIdentity{HomeMCC: "001", HomeMNC: "01", IMSI: "001010123456789"}
	pani := resolveSessionPAccessNetworkInfo(identity, nil)
	if pani != "" {
		t.Fatalf("disabled profile PANI = %q, want empty", pani)
	}
	client, peer := net.Pipe()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client connection: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := peer.Close(); err != nil {
			t.Errorf("close peer connection: %v", err)
		}
	})
	session := &Session{
		request:   vowifi.IMSRequest{Identity: identity},
		transport: "tcp",
		conn:      client,
	}
	call := &imsCall{
		target: "sip:callee@example.test",
		from:   "<sip:caller@example.test>;tag=local",
		to:     "<sip:callee@example.test>;tag=remote",
		callID: "pani-disabled-call",
	}

	request := string(session.buildDialogRequest(call, "BYE", 2))
	if strings.Contains(request, "\r\nP-Access-Network-Info:") {
		t.Fatalf("BYE contains disabled P-Access-Network-Info header:\n%s", request)
	}
}

func TestCallOriginatingIdentitiesFallBackToRegisteredIMPU(t *testing.T) {
	session := &Session{
		identity: identitySet{
			domain: "ims.mnc033.mcc234.3gppnetwork.org",
			public: "sip:234330000000001@ims.mnc033.mcc234.3gppnetwork.org",
		},
	}
	from, preferred, source := session.callOriginatingIdentitiesLocked(vowifi.CarrierProfile{})
	if from != session.identity.public || preferred != session.identity.public || source != "registered_impu" {
		t.Fatalf("fallback identities = (%q, %q, %q)", from, preferred, source)
	}
}

func TestCallTargetURIUsesPhoneContextOnlyForLocalNumbers(t *testing.T) {
	domain := "ims.mnc033.mcc234.3gppnetwork.org"
	if got := callTargetURI("888", domain, vowifi.CarrierProfile{IMSDialURIScheme: "tel"}); got != "tel:888;phone-context="+domain {
		t.Fatalf("local target = %q", got)
	}
	if got := callTargetURI("+447700900123", domain, vowifi.CarrierProfile{IMSDialURIScheme: "tel"}); got != "tel:+447700900123" {
		t.Fatalf("global target = %q", got)
	}
	if got := callTargetURI("888", domain, vowifi.CarrierProfile{IMSDialURIScheme: "sip"}); got != "sip:888@"+domain {
		t.Fatalf("SIP target = %q", got)
	}
	if got := callTargetURI("888", domain, vowifi.CarrierProfile{IMSDialURIScheme: "sip", IMSUserEqPhone: true}); got != "sip:888@"+domain+";user=phone" {
		t.Fatalf("SIP user=phone target = %q", got)
	}
}

func TestCallResponseDiagnosticIncludesNetworkReason(t *testing.T) {
	response := &sipResponse{
		StatusCode: 487,
		Reason:     "Request Terminated",
		Headers: map[string][]string{
			"reason": {`Q.850;cause=31;text="Normal, unspecified"`},
		},
	}
	want := `Request Terminated; Reason: Q.850;cause=31;text="Normal, unspecified"`
	if got := callResponseDiagnostic(response); got != want {
		t.Fatalf("diagnostic = %q, want %q", got, want)
	}
}

func TestRejectedInviteACKUsesOriginalTransaction(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	session := &Session{
		provider:  &Provider{config: Config{UserAgent: "VoCat Test"}},
		request:   vowifi.IMSRequest{Identity: vowifi.SIMIdentity{HomeMCC: "234", HomeMNC: "33"}},
		identity:  identitySet{domain: "ims.mnc033.mcc234.3gppnetwork.org"},
		transport: "tcp",
		conn:      client,
	}
	call := &imsCall{
		callID:       "call-1",
		inviteTarget: "sip:888@ims.mnc033.mcc234.3gppnetwork.org",
		from:         "<sip:+447700900123@ims.mnc033.mcc234.3gppnetwork.org>;tag=local",
		to:           "<sip:888@ims.mnc033.mcc234.3gppnetwork.org>",
		branch:       "original-branch",
		cseq:         41,
		routes:       []string{"<sip:pcscf.test;lr>"},
	}
	response := &sipResponse{StatusCode: 487, Headers: map[string][]string{
		"to": {"<sip:888@ims.mnc033.mcc234.3gppnetwork.org>;tag=tas"},
	}}
	ackResult := make(chan string, 1)
	go func() {
		buffer := make([]byte, 4096)
		count, _ := peer.Read(buffer)
		ackResult <- string(buffer[:count])
	}()
	if err := session.sendRejectedInviteACK(call, response); err != nil {
		t.Fatal(err)
	}
	ack := <-ackResult
	for _, expected := range []string{
		"ACK sip:888@ims.mnc033.mcc234.3gppnetwork.org SIP/2.0\r\n",
		"branch=z9hG4bKoriginal-branch;rport",
		"To: <sip:888@ims.mnc033.mcc234.3gppnetwork.org>;tag=tas\r\n",
		"CSeq: 41 ACK\r\n",
	} {
		if !strings.Contains(ack, expected) {
			t.Fatalf("rejected INVITE ACK omitted %q:\n%s", expected, ack)
		}
	}
}
