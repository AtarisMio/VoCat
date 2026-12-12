package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

type yakSMSProbe struct {
	registeredAt time.Time
	extensions   map[string]string
	online       map[string]bool
	alerts       int
	previews     [][3]string
	onPreview    func() error
	delivered    [][3]string
	failure      error
	alertErr     error
}

func (p *yakSMSProbe) SMSRoute(id, rev string) sipbridge.SMSRoute {
	return sipbridge.SMSRoute{DeviceID: id, Extension: p.extensions[id], Registered: p.online[id], RegisteredAt: p.registeredAt, Revision: rev + "-pinned"}
}
func (p *yakSMSProbe) SendDeviceSMS(_ context.Context, route sipbridge.SMSRoute, from, body string) error {
	p.delivered = append(p.delivered, [3]string{route.Extension, from, body})
	if route.DeviceID == "b" {
		return p.failure
	}
	return nil
}
func (p *yakSMSProbe) AlertSMS(context.Context) error { p.alerts++; return p.alertErr }

func newYakSMSFixture(t *testing.T) (*Server, *yakSMSProbe) {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, id := range []string{"a", "b", "c", "unassigned"} {
		if err := db.UpsertDevice(t.Context(), store.Device{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.EnsureYakSMSQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	return &Server{store: db, logger: regionTestLogger()}, &yakSMSProbe{extensions: map[string]string{"a": "1001", "b": "1002", "c": "1003"}, online: map[string]bool{"a": true, "b": false, "c": true}}
}

func TestYakSMSOriginalBodyAndAccountIsolation(t *testing.T) {
	ctx := t.Context()
	s, p := newYakSMSFixture(t)
	d := newYakSMSDispatcher(s, p)
	tick := func() {
		t.Helper()
		if err := d.tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const original = "  [原文] 您好 📮\r\n下一行  "
	for _, msg := range []store.SMSMessage{
		{DeviceID: "b", Peer: "Example", Body: original, Direction: "inbound"},
		{DeviceID: "c", Peer: "Example", Body: original, Direction: "received"},
		{DeviceID: "a", Peer: "Example", Body: original, Direction: "inbound"},
		{DeviceID: "a", Peer: "Example", Body: "outgoing", Direction: "outbound"},
		{DeviceID: "unassigned", Peer: "Example", Body: "no account", Direction: "inbound"},
		{DeviceID: "a", Peer: "Example", Body: "//VVM:SYNC:ev=NM;id=51;c=9;t=v;s=15555550123;dt=30/11/2026 13:53 -0800;l=55", Direction: "inbound"},
		{DeviceID: "a", Peer: "Example", Body: "   ", Direction: "inbound"},
	} {
		if _, err := s.store.SaveSMSMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	tick()
	if p.alerts != 1 || len(p.delivered) != 2 || p.delivered[0] != [3]string{"1003", "Example", original} || p.delivered[1] != [3]string{"1001", "Example", original} {
		t.Fatalf("offline account blocked or contaminated online deliveries: %+v", p)
	}
	d = newYakSMSDispatcher(s, p)
	latest, err := s.store.LatestSMSMessageID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.cursor = latest // simulate a restart with the SMS archive already present
	p.online["b"] = true
	tick()
	tick()
	if p.alerts != 1 || len(p.delivered) != 3 || p.delivered[2] != [3]string{"1002", "Example", original} {
		t.Fatalf("bad queued delivery: %+v", p)
	}
	if refs, err := s.store.PendingYakSMS(ctx); err != nil || len(refs) != 0 {
		t.Fatal("acknowledged rows remained queued")
	}
}

func TestYakSMSNeverReplaysToReplacementOrAfterUncertainWrite(t *testing.T) {
	for _, scenario := range []string{"replacement", "removed", "rejected", "unconfirmed", "alert failed", "offline before write"} {
		t.Run(scenario, func(t *testing.T) {
			s, p := newYakSMSFixture(t)
			ctx := t.Context()
			d := newYakSMSDispatcher(s, p)
			if _, err := s.store.SaveSMSMessage(ctx, store.SMSMessage{DeviceID: "b", Peer: "Same", Body: "body", Direction: "inbound"}); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "rejected":
				p.online["b"] = true
				p.failure = errors.New("handset rejected SIP message (SIP 415)")
			case "unconfirmed":
				p.online["b"] = true
				p.failure = endpoint.ErrMessageUnconfirmed
			case "offline before write":
				p.online["b"] = true
				p.failure = endpoint.ErrMessageOffline
			case "alert failed":
				p.alertErr = context.DeadlineExceeded
			}
			if err := d.tick(ctx); err != nil && scenario != "alert failed" {
				t.Fatal(err)
			}
			p.failure = nil
			p.alertErr = nil
			p.online["b"] = true
			want := 0
			switch scenario {
			case "replacement":
				p.extensions["b"] = "1004"
			case "removed":
				delete(p.extensions, "b")
			case "unconfirmed", "alert failed", "rejected":
				want = 1
			case "offline before write":
				want = 2 // one failed preflight, one confirmed
			}
			for i := 0; i < 2; i++ {
				if err := d.tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if (scenario == "unconfirmed" || scenario == "rejected") && p.alerts != 1 {
				t.Fatal("missing reminder after failed write")
			}
			if len(p.delivered) != want {
				t.Fatal("wrong delivery count", len(p.delivered))
			}
			if refs, err := s.store.PendingYakSMS(ctx); err != nil || len(refs) != 0 {
				t.Fatal("stale references retained")
			}
		})
	}
}

func TestYakSMSTemporaryRefusalPausesOnlyOneAccount(t *testing.T) {
	s, p := newYakSMSFixture(t)
	ctx := t.Context()
	d := newYakSMSDispatcher(s, p)
	p.online["b"] = true
	p.failure = &endpoint.MessageDeferred{Delay: time.Minute}
	for i, id := range []string{"b", "b", "c"} {
		if _, err := s.store.SaveSMSMessage(ctx, store.SMSMessage{
			DeviceID: id, Peer: "Example", Direction: "inbound", Body: []string{"first", "second", "third"}[i],
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := d.tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.delivered) != 2 || p.delivered[1][0] != "1003" || p.alerts != 1 {
		t.Fatal("delivery not isolated")
	}
	p.failure = nil
	delete(d.paused, "1002")
	if err := d.tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.delivered) != 4 || p.delivered[2][2] != "first" || p.delivered[3][2] != "second" || p.alerts != 1 {
		t.Fatal("lost order or sent another notification")
	}
}
