package yakpush

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeReceiverExport(n int) deviceExport {
	hash := func(field string) []byte {
		raw := sha256.Sum256([]byte(fmt.Sprintf("offline test %d %s", n, field)))
		return raw[:]
	}
	return deviceExport{
		Endpoint: "https://api.push.apple.com", Topic: "com.yakteam.phone.voip", Environment: "production",
		Token: hex.EncodeToString(hash("voip")), AlertToken: hex.EncodeToString(hash("alert")),
		PushSecret: base64.StdEncoding.EncodeToString(hash("secret")),
	}
}

func receiverTestJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func receiverTestSettings(t *testing.T, migrate bool) *Settings {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSettings(dir, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Multi() {
		t.Fatal("multiple receivers implicitly enabled")
	}
	if !migrate {
		if err := s.EnableReceivers(""); err != nil {
			t.Fatal(err)
		}
	}
	view, err := s.Save(receiverTestJSON(t, fakeReceiverExport(0)), true, true)
	if err != nil || !view.Configured || view.State != "applying" {
		t.Fatal("initial settings not pending")
	}
	return s
}

func ackReceiverSettings(t *testing.T, s *Settings) {
	t.Helper()
	data := receiverTestJSON(t, map[string]string{"revision": s.SMSRevision(), "state": "ready"})
	if err := os.WriteFile(filepath.Join(s.directory, "status.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if s.View().State != "ready" {
		t.Fatal("missing supervisor acknowledgement")
	}
}

func receiverSnapshot(t *testing.T, s *Settings) receivers {
	t.Helper()
	book, err := s.currentBook()
	if err != nil {
		t.Fatal(err)
	}
	return book
}

func addTestReceiver(t *testing.T, s *Settings, n int, options ReceiverOptions) ReceiverOptions {
	t.Helper()
	out, err := s.UpdateReceiver(options, receiverTestJSON(t, fakeReceiverExport(n)))
	if err != nil {
		t.Fatal(err)
	}
	return out.Devices[len(out.Devices)-1].ReceiverOptions
}

func TestReceiversMigrateWithoutChangingSupervisorSettings(t *testing.T) {
	s := receiverTestSettings(t, true)
	ackReceiverSettings(t, s)
	path := filepath.Join(s.directory, "device.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://push.example.com:45678"
	if err := s.EnableReceivers(origin); err != nil {
		t.Fatal(err)
	}
	book := receiverSnapshot(t, s)
	if len(book.Devices) != 1 || book.Devices[0].ID != "primary" || book.Devices[0].Config != fakeReceiverExport(0) || !s.Multi() || !s.AllowsCalls() {
		t.Fatal("legacy primary was not migrated")
	}
	targets, multi, err := s.AlertTargets("1001")
	if err != nil || multi || len(targets) != 1 || !targets[0].Preview {
		t.Fatal("single-device delivery changed")
	}
	extra := addTestReceiver(t, s, 1, ReceiverOptions{Name: "  Tablet  ", CallsEnabled: true, SMSEnabled: true, Extensions: []string{"1001", "1002"}})
	if extra.Name != "Tablet" || len(extra.ID) != 32 || extra.ID == "primary" {
		t.Fatal("unexpected new device")
	}
	if _, err := s.ReceiverAction(extra.ID, "copy"); err != nil {
		t.Fatal(err)
	}
	book = receiverSnapshot(t, s)
	view, err := s.Receivers()
	if err != nil || len(view.Devices) != 2 || !view.CallbackAvailable || view.CallbackURL != "" || !view.Devices[1].CallbackEnabled {
		t.Fatal("bad masked device list")
	}
	data := receiverTestJSON(t, view)
	for i, d := range book.Devices {
		if view.Devices[i].MaskedConfig != maskExport(d.Config) {
			t.Fatal("wrong masked configuration")
		}
		for _, sensitive := range []string{d.Config.Token, d.Config.AlertToken, d.Config.PushSecret, d.CallbackKey, d.Tag, book.Revision, book.PrimarySource} {
			if sensitive != "" && strings.Contains(data, sensitive) {
				t.Fatal("private field returned in ordinary device view")
			}
		}
	}
	info, err := os.Stat(s.bookPath())
	if err != nil || info.Mode() != 0600 {
		t.Fatal("unsafe registry permissions")
	}
	reopened, err := OpenSettings(s.directory, netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.EnableReceivers(origin); err != nil {
		t.Fatal(err)
	}
	if got := receiverSnapshot(t, reopened); receiverTestJSON(t, got) != receiverTestJSON(t, book) {
		t.Fatal("restart overwrote registry")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || !bytes.Equal(before, after) || reopened.SMSRevision() != s.SMSRevision() {
		t.Fatal("migration or secondary update rewrote device.json")
	}
}

func TestReceiversRejectInvalidSettingsWithoutChangingRegistry(t *testing.T) {
	s := receiverTestSettings(t, false)
	valid := ReceiverOptions{Name: "tablet", Extensions: []string{"1001"}}
	opts := addTestReceiver(t, s, 1, valid)
	before := receiverSnapshot(t, s)
	for _, o := range []ReceiverOptions{
		{Name: " "}, {Name: "bad\nname"}, {Name: strings.Repeat("字", 41)}, {Name: string([]byte{0xff})},
		{Name: "tablet", Extensions: []string{""}}, {Name: "tablet", Extensions: []string{"abc"}},
		{Name: "tablet", Extensions: []string{"1002", "1002"}}, {Name: "tablet", Extensions: []string{strings.Repeat("1", 17)}},
		{Name: "tablet", Extensions: make([]string, 65)}, {Name: "tablet", ID: "primary"},
	} {
		if _, err := s.UpdateReceiver(o, receiverTestJSON(t, fakeReceiverExport(2))); !errors.Is(err, ErrReceiver) {
			t.Fatalf("accepted invalid options or wrong error: %v", err)
		}
	}
	for _, raw := range []string{"", "{}", "invalid"} {
		if _, err := s.UpdateReceiver(valid, raw); !errors.Is(err, ErrInvalidDeviceExport) {
			t.Fatal("accepted empty or invalid device export")
		}
	}
	for _, original := range []deviceExport{fakeReceiverExport(0), fakeReceiverExport(1)} {
		collision := fakeReceiverExport(2)
		collision.AlertToken = strings.ToUpper(original.Token)
		if _, err := s.UpdateReceiver(valid, receiverTestJSON(t, collision)); !errors.Is(err, ErrDuplicate) {
			t.Fatal("case-insensitive token collision accepted")
		}
	}
	if _, err := s.Save(receiverTestJSON(t, fakeReceiverExport(1)), true, true); !errors.Is(err, ErrDuplicate) {
		t.Fatal("primary can steal secondary token")
	}
	if _, err := s.ReceiverAction(opts.ID, "copy"); !errors.Is(err, ErrCallbackUnavailable) {
		t.Fatal("callback issued without HTTPS origin")
	}
	if _, err := s.ReceiverAction("primary", "remove"); !errors.Is(err, ErrReceiver) {
		t.Fatal("primary removed")
	}
	if _, err := s.ReceiverAction(opts.ID, "invalid"); !errors.Is(err, ErrReceiver) {
		t.Fatal("invalid action accepted")
	}
	if receiverSnapshot(t, s).Revision != before.Revision {
		t.Fatal("failed operation altered registry")
	}
	for i := len(before.Devices); i < maxReceivers; i++ {
		addTestReceiver(t, s, i, valid)
	}
	if _, err := s.UpdateReceiver(valid, receiverTestJSON(t, fakeReceiverExport(maxReceivers))); !errors.Is(err, ErrReceiverLimit) {
		t.Fatal("accepted too many devices")
	}
}

func TestReceiversFailClosedOnUnsafeOrReplacedRegistry(t *testing.T) {
	for _, kind := range []string{"mode", "symlink", "oversize", "malformed", "other primary"} {
		t.Run(kind, func(t *testing.T) {
			s := receiverTestSettings(t, false)
			ackReceiverSettings(t, s)
			path := s.bookPath()
			var err error
			switch kind {
			case "mode":
				err = os.Chmod(path, 0644)
			case "symlink":
				if err = os.Rename(path, path+".copy"); err == nil {
					err = os.Symlink(path+".copy", path)
				}
			case "oversize":
				err = os.WriteFile(path, make([]byte, 128<<10+1), 0600)
			case "malformed":
				err = os.WriteFile(path, []byte("{"), 0600)
			case "other primary":
				book := receiverSnapshot(t, s)
				book.PrimarySource = source(fakeReceiverExport(1))
				err = os.WriteFile(path, []byte(receiverTestJSON(t, book)), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Receivers(); !errors.Is(err, ErrReceiverUnavailable) || s.View().State != "error" || s.AllowsCalls() {
				t.Fatal("unsafe or mismatched registry accepted")
			}
			if _, err := s.UpdateReceiver(ReceiverOptions{ID: "primary", Name: "changed"}, ""); !errors.Is(err, ErrReceiverUnavailable) {
				t.Fatal("unsafe file overwritten")
			}
		})
	}
}

func newReceiverRelay(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := NewSelfHosted(srv.URL, sidecarTestKey)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func checkReceiverRequest(t *testing.T, r *http.Request, path, revision string, want map[string]string) string {
	t.Helper()
	if r.Method != "POST" || r.URL.RequestURI() != path || r.Header.Get("Authorization") != "Bearer "+sidecarTestKey ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-VoCat-Revision") != revision {
		t.Error("unexpected receiver request or missing authentication")
	}
	var fields map[string]string
	if json.NewDecoder(r.Body).Decode(&fields) != nil || !maps.Equal(fields, want) {
		t.Error("missing or unexpected relay request fields")
	}
	return r.Header.Get("X-VoCat-Receiver")
}

func TestReceiversParallelCallFanout(t *testing.T) {
	s := receiverTestSettings(t, false)
	second := addTestReceiver(t, s, 1, ReceiverOptions{Name: "tablet", CallsEnabled: true, Extensions: []string{"1001"}})
	addTestReceiver(t, s, 2, ReceiverOptions{Name: "other", CallsEnabled: true, Extensions: []string{"1002"}})
	addTestReceiver(t, s, 3, ReceiverOptions{Name: "SMS only", SMSEnabled: true})
	revision := receiverSnapshot(t, s).Revision
	var received atomic.Int32
	var ids sync.Map
	both := make(chan struct{})
	c := newReceiverRelay(t, func(w http.ResponseWriter, r *http.Request) {
		id := checkReceiverRequest(t, r, "/v2/call", revision, map[string]string{"caller_uri": "sip:alice@example.com", "caller_name": "alice", "call_id": "same-call"})
		if id != "primary" && id != second.ID {
			t.Error("unsubscribed device received call")
		}
		if _, dup := ids.LoadOrStore(id, true); dup {
			t.Error("duplicate notification")
		}
		if received.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(2 * time.Second):
			t.Error("push attempts were not concurrent")
		}
		if id == "primary" {
			http.Error(w, "private reason", http.StatusGone)
		}
	})
	notify := func() error { return s.NotifyCall(t.Context(), c, "1001", "sip:alice@example.com", "same-call") }
	if err := notify(); err != nil || received.Load() != 0 {
		t.Fatal("unacknowledged configuration used")
	}
	ackReceiverSettings(t, s)
	if err := notify(); err == nil || strings.Contains(err.Error(), "private") || received.Load() != 2 {
		t.Fatal("failed receiver suppressed other delivery or leaked details")
	}
	if c.receiverID != "" || c.receiverRevision != "" {
		t.Fatal("mutable shared client")
	}
	if _, err := s.Save("", false, true); err != nil {
		t.Fatal(err)
	}
	ackReceiverSettings(t, s)
	if err := notify(); err != nil || received.Load() != 2 {
		t.Fatal("calls sent after global disable")
	}
}

func TestReceiversAlertPrivacyAndRetiredSubscriptions(t *testing.T) {
	s := receiverTestSettings(t, false)
	ackReceiverSettings(t, s)
	primary := receiverSnapshot(t, s).Devices[0].ReceiverOptions
	primary.SMSEnabled = false
	if _, err := s.UpdateReceiver(primary, ""); err != nil {
		t.Fatal(err)
	}
	extra := addTestReceiver(t, s, 1, ReceiverOptions{Name: "tablet", SMSEnabled: true, PreviewBody: true, Extensions: []string{"1001"}})
	addTestReceiver(t, s, 2, ReceiverOptions{Name: "calls", CallsEnabled: true})
	addTestReceiver(t, s, 3, ReceiverOptions{Name: "other", SMSEnabled: true, Extensions: []string{"1002"}})
	targets := func() []AlertTarget {
		list, multi, err := s.AlertTargets("1001")
		if err != nil || !multi {
			t.Fatal("missing receiver list")
		}
		return list
	}
	current := func() AlertTarget {
		list := targets()
		if len(list) != 1 {
			t.Fatal("wrong target count")
		}
		return list[0]
	}
	type alert struct {
		id, rev string
		body    map[string]string
	}
	events := make(chan alert, 16)
	c := newReceiverRelay(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.URL.Path != "/v2/alert" || r.Header.Get("Authorization") != "Bearer "+sidecarTestKey || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("unexpected alert endpoint")
		}
		events <- alert{r.Header.Get("X-VoCat-Receiver"), r.Header.Get("X-VoCat-Revision"), body}
	})
	send := func(tag AlertTarget, ext, revision string, want map[string]string) {
		t.Helper()
		ctx := ContextWithSMSRevision(t.Context(), revision)
		err := s.WithSMS(ctx, func() error { return s.NotifyTarget(ctx, c, tag, ext, "title", "body") })
		if err != nil {
			t.Fatal(err)
		}
		if want == nil {
			if len(events) != 0 {
				t.Fatal("retired or mismatched receiver was notified")
			}
			return
		}
		if len(events) != 1 {
			t.Fatal("missing or duplicate notification")
		}
		got := <-events
		if got.id != extra.ID || got.rev != receiverSnapshot(t, s).Revision || !maps.Equal(got.body, want) {
			t.Fatal("wrong recipient, revision or alert privacy")
		}
	}
	rev := s.SMSRevision()
	preview := current()
	if !preview.Preview {
		t.Fatal("expected opt-in preview")
	}
	send(preview, "1002", rev, nil)
	send(preview, "1001", "old", nil)
	send(preview, "1001", rev, map[string]string{"title": "title", "body": "body"})
	extra.PreviewBody = false
	if _, err := s.UpdateReceiver(extra, ""); err != nil {
		t.Fatal(err)
	}
	send(preview, "1001", rev, map[string]string{})
	generic := current()
	extra.PreviewBody = true
	if _, err := s.UpdateReceiver(extra, ""); err != nil {
		t.Fatal(err)
	}
	send(generic, "1001", rev, map[string]string{})
	extra.Extensions = []string{"1002"}
	if _, err := s.UpdateReceiver(extra, ""); err != nil {
		t.Fatal(err)
	}
	if len(targets()) != 0 {
		t.Fatal("old extension still subscribed")
	}
	extra.Extensions = []string{"1001"}
	if _, err := s.UpdateReceiver(extra, ""); err != nil {
		t.Fatal(err)
	}
	send(preview, "1001", rev, nil)
	prior := current()
	if _, err := s.UpdateReceiver(extra, receiverTestJSON(t, fakeReceiverExport(4))); err != nil {
		t.Fatal(err)
	}
	send(prior, "1001", rev, nil)
	prior = current()
	if _, err := s.Save("", true, false); err != nil {
		t.Fatal(err)
	}
	ackReceiverSettings(t, s)
	send(prior, "1001", s.SMSRevision(), nil)
	if _, err := s.Save("", true, true); err != nil {
		t.Fatal(err)
	}
	ackReceiverSettings(t, s)
	send(prior, "1001", rev, nil)
	if _, err := s.ReceiverAction(extra.ID, "remove"); err != nil {
		t.Fatal(err)
	}
	send(prior, "1001", s.SMSRevision(), nil)
	view, err := s.Receivers()
	if err != nil || slices.ContainsFunc(view.Devices, func(d ReceiverView) bool { return d.ID == extra.ID }) {
		t.Fatal("device still present")
	}
	if _, err := s.UpdateReceiver(extra, ""); !errors.Is(err, ErrReceiverNotFound) {
		t.Fatal("removed device updated")
	}
}

func TestReceiverWakeRequiresMatchingSubscription(t *testing.T) {
	s := receiverTestSettings(t, false)
	ackReceiverSettings(t, s)
	primary := receiverSnapshot(t, s).Devices[0].ReceiverOptions
	primary.Extensions = []string{"1001"}
	if _, err := s.UpdateReceiver(primary, ""); err != nil {
		t.Fatal(err)
	}
	addTestReceiver(t, s, 1, ReceiverOptions{Name: "tablet", SMSEnabled: true})
	if !s.CanWake("1001") || s.CanWake("1002") {
		t.Fatal("wrong extension wake eligibility")
	}
	primary.CallsEnabled = false
	if _, err := s.UpdateReceiver(primary, ""); err != nil {
		t.Fatal(err)
	}
	if s.CanWake("1001") {
		t.Fatal("no call subscribers")
	}
}
