package endpoint

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMultiDeviceRegistrationIsolation(t *testing.T) {
	cfg, client := sharedConfig(t)
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	first, second := sharedPhone(t, e, client), sharedPhone(t, e, client)
	// These handsets deliberately advertise the same Contact, Call-ID and CSeq.
	first.bind("1002", secondPass, false)
	a, _ := e.LookupExtension("1002")
	second.bind("1002", secondPass, false)
	b, _ := e.LookupExtension("1002")
	if a.flow == b.flow || a.peer == b.peer || a.user != b.user {
		t.Fatal("expected independent flows with identical Contacts")
	}
	check := func(want ...Binding) {
		t.Helper()
		got := e.LookupExtensions("1002")
		if !slices.Equal(got, want) {
			t.Fatalf("unexpected registration set or order, got %d, want %d", len(got), len(want))
		}
		latest, ok := e.LookupExtension("1002")
		if ok != (len(want) != 0) || ok && latest != want[0] {
			t.Fatal("latest flow inconsistent with snapshot")
		}
		for _, binding := range got {
			if !e.current(binding) {
				t.Fatal("reported non-current binding")
			}
		}
	}
	check(b, a)
	first.bind("1002", secondPass, false)
	check(b, a)
	second.bind("1002", secondPass, true)
	check(a)
	if e.current(b) {
		t.Fatal("signed out binding remained current")
	}
	second.bind("1002", secondPass, false)
	c, _ := e.LookupExtension("1002")
	if c == b {
		t.Fatal("revived a stale registration")
	}
	check(c, a)
	e.mu.Lock()
	e.bindings["1002"][0].expiry = time.Now().Add(-time.Second)
	e.mu.Unlock()
	check(a)
	second.bind("1002", secondPass, false)
	d, _ := e.LookupExtension("1002")
	check(d, a)
	_ = second.conn.Close()
	select {
	case <-d.flow.done:
	case <-time.After(2 * time.Second):
		t.Fatal("peer disconnect not observed")
	}
	check(a)
	third := sharedPhone(t, e, client)
	third.bind("1002", secondPass, false)
	third.bind("1001", testPassword, false)
	v, err := (Config{Extension: "1002", Password: rand.Text()}).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Additional["1002"] = v
	if err := e.ReplaceAccounts(cfg); err != nil {
		t.Fatal(err)
	}
	check()
	if len(e.LookupExtensions("1001")) != 1 || len(e.LookupExtensions("unknown")) != 0 {
		t.Fatal("credential rotation affected another account")
	}
}

func TestMultiDeviceTLSMessagingAndDialing(t *testing.T) {
	cfg, client := sharedConfig(t)
	cfg.OnInvite = func(ctx context.Context, in IncomingInvite) {
		if !in.Current() || in.Extension != "1002" {
			t.Error("wrong originating account")
		}
		in.Reject(486)
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	first, second := sharedPhone(t, e, client), sharedPhone(t, e, client)
	first.bind("1002", secondPass, false)
	a, _ := e.LookupExtension("1002")
	second.bind("1002", secondPass, false)
	b, _ := e.LookupExtension("1002")
	send := func(binding Binding, phone *sharedHandset) {
		t.Helper()
		result := make(chan error, 1)
		go func() { result <- e.SendMessage(t.Context(), binding, "Example", "test") }()
		req := phone.read()
		if !strings.HasPrefix(req, "MESSAGE sips:shared-phone@"+phone.conn.LocalAddr().String()+" ") || !strings.Contains(header(req, "To"), "sip:1002@") {
			t.Fatal("message routed to wrong flow or extension")
		}
		phone.answerMessage(req, "200 OK")
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	send(a, first)
	send(b, second)
	for i, phone := range []*sharedHandset{first, second} {
		seq := 20 + 10*i
		challenge := phone.inviteChallenge(seq)
		phone.request("INVITE", "1002", "", authFor(t, challenge, "1002", secondPass, "INVITE", dialURI), seq+1)
		checkResponse(t, phone.read(), 100)
		checkResponse(t, phone.read(), 486)
	}
	// A collision on the first handset cannot affect the second.
	first.bind("1001", testPassword, false)
	if err := e.SendMessage(t.Context(), a, "Example", "test"); !errors.Is(err, ErrMessageOffline) {
		t.Fatal("ambiguous flow accepted")
	}
	send(b, second)
	second.request("INVITE", "1001", "", "", 50)
	checkResponse(t, second.read(), 403)
	first.bindMessage("1002", secondPass, "sips:updated@example.invalid")
	if e.current(a) || !e.current(b) || len(e.LookupExtensions("1002")) != 2 {
		t.Fatal("changed contact did not replace exactly one binding")
	}
}
