package endpoint

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLateACKAfterCarrierRelease(t *testing.T) {
	cfg, client := sharedConfig(t)
	released := make(chan error, 1)
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		_, _, err := invite.Answer([]byte("answer"))
		released <- err
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	phone := sharedPhone(t, e, client)
	phone.bind("1002", secondPass, false)
	challenge := phone.inviteChallenge(1)
	if err := phone.conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	phone.request("INVITE", "1002", "", authFor(t, challenge, "1002", secondPass, "INVITE", dialURI), 2)
	checkResponse(t, phone.read(), 100)
	answer := phone.read()
	checkResponse(t, answer, 200)
	started := time.Now()
	select {
	case err := <-released:
		if err != context.DeadlineExceeded || time.Since(started) < 7*time.Second {
			t.Fatal("unacknowledged call accepted or released too early")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("carrier still held while waiting for a late ACK")
	}

	// A retransmission after the bridge returns must keep the same dialog.
	// Drain any earlier retransmissions queued while the handset was silent.
	for {
		res := phone.read()
		if res != answer {
			t.Fatal("changed the answer or sent a BYE before receiving ACK")
		}
		if time.Since(started) > 9*time.Second {
			break
		}
	}
	phone.request("ACK", "1002", header(answer, "To"), "", 2)
	bye := phone.read()
	if !strings.HasPrefix(bye, "BYE ") || header(bye, "Call-ID") != header(answer, "Call-ID") ||
		header(bye, "From") != header(answer, "To") || header(bye, "To") != header(answer, "From") {
		t.Fatal("late ACK did not end its original dialog")
	}
	phone.send(fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n", header(bye, "Via"), header(bye, "From"), header(bye, "To"), header(bye, "Call-ID"), header(bye, "CSeq")))
}
