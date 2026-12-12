package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"vocat/internal/sipbridge"
	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

func (p *yakSMSProbe) PreviewSMS(ctx context.Context, r sipbridge.SMSRoute, title, body string) error {
	p.previews = append(p.previews, [3]string{r.Extension, title, body})
	if p.onPreview != nil {
		return p.onPreview()
	}
	return nil
}

func TestYakSMSPreviewPerAccountThenReplayOriginal(t *testing.T) {
	s, p := newYakSMSFixture(t)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, s, cfg)
	p.online["c"] = false
	d := newYakSMSDispatcher(s, p)
	const original = "  【提示】你好📩\r\n下一行  "
	saveReplaySMS(t, s, "b", original)
	saveReplaySMS(t, s, "a", "online")
	saveReplaySMS(t, s, "unassigned", "unassigned")
	saveReplaySMS(t, s, "c", "second account")
	last := saveReplaySMS(t, s, "b", "second SMS")
	replayTick(t, d)
	want := [][3]string{{"1002", "b · Example", original}, {"1003", "c · Example", "second account"}, {"1002", "b · Example", "second SMS"}}
	if !slices.Equal(p.previews, want) || p.alerts != 0 || len(p.delivered) != 1 || p.delivered[0][0] != "1001" {
		t.Fatal("missing, misrouted or coalesced preview, or duplicate online notification")
	}
	d = newYakSMSDispatcher(s, p)
	d.cursor = last
	replayTick(t, d)
	p.online["b"], p.online["c"] = true, true
	replayTick(t, d)
	replayTick(t, d)
	if !slices.Equal(p.previews, want) || p.alerts != 0 || !slices.Equal(p.delivered[1:], [][3]string{
		{"1002", "Example", original}, {"1003", "Example", "second account"}, {"1002", "Example", "second SMS"},
	}) {
		t.Fatal("preview changed SIP body, recipient, or durable alert state")
	}
}

func TestYakSMSPreviewNeverExposesOlderOrAlreadyAlertedSMS(t *testing.T) {
	s, p := newYakSMSFixture(t)
	d := newYakSMSDispatcher(s, p)
	saveReplaySMS(t, s, "b", "generic only")
	replayTick(t, d)
	saveReplaySMS(t, s, "b", "before opt-in")
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, s, cfg)
	saveReplaySMS(t, s, "b", "new")
	cfg.PollSeconds++
	saveReplayPolicy(t, s, cfg)
	replayTick(t, d)
	replayTick(t, d)
	if len(p.previews) != 1 || p.previews[0][2] != "new" || p.alerts != 2 {
		t.Fatal("changing preferences exposed or re-alerted earlier messages")
	}
	cfg.PreviewBody = false
	saveReplayPolicy(t, s, cfg)
	saveReplaySMS(t, s, "b", "generic again")
	replayTick(t, d)
	if len(p.previews) != 1 || p.alerts != 3 {
		t.Fatal("preview after opt-out")
	}
}

func TestYakSMSPreviewRelayFailureKeepsSIPAndRetriesOnlyUnsent(t *testing.T) {
	for _, state := range []string{"retry", "reassigned", "deleted", "disabled", "registered"} {
		t.Run(state, func(t *testing.T) {
			s, p := newYakSMSFixture(t)
			d := newYakSMSDispatcher(s, p)
			cfg := store.DefaultYakSMSReplayPolicy()
			cfg.PreviewBody = true
			saveReplayPolicy(t, s, cfg)
			p.onPreview = func() error {
				if len(p.previews) == 2 {
					return errors.New("unavailable")
				}
				return nil
			}
			saveReplaySMS(t, s, "b", "one")
			id := saveReplaySMS(t, s, "b", "two")
			saveReplaySMS(t, s, "a", "live")
			if d.tick(t.Context()) == nil || len(p.previews) != 2 || len(p.delivered) != 1 {
				t.Fatal("failed alert blocked live delivery")
			}
			refs, err := s.store.PendingYakSMS(t.Context())
			if err != nil || len(refs) != 2 || !refs[0].Alerted || refs[1].Alerted {
				t.Fatal("lost per-message progress")
			}
			switch state {
			case "reassigned":
				p.extensions["b"] = "1005"
			case "deleted":
				if err := s.store.DeleteSMSMessage(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				cfg.PreviewBody = false
				saveReplayPolicy(t, s, cfg)
			case "registered":
				p.online["b"] = true
			}
			d.nextAlert = time.Time{}
			replayTick(t, d)
			replayTick(t, d)
			if state == "retry" {
				if len(p.previews) != 3 || p.previews[2][2] != "two" {
					t.Fatal("wrong retry")
				}
			} else if len(p.previews) != 2 {
				t.Fatal("unsafe or redundant preview retry")
			}
			if state == "registered" && (len(p.delivered) != 3 || p.delivered[2][2] != "two") {
				t.Fatal("alert failure consumed SIP delivery")
			}
			if state == "disabled" && p.alerts != 1 {
				t.Fatal("missing generic after opt-out")
			}
		})
	}
}

func TestYakSMSPreviewUnconfirmedAndTitleSafety(t *testing.T) {
	s, p := newYakSMSFixture(t)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, s, cfg)
	p.online["b"] = true
	p.failure = endpoint.ErrMessageUnconfirmed
	if err := s.store.UpsertDevice(t.Context(), store.Device{ID: "b", Name: "\r\n移动\u202e" + strings.Repeat("📩", 100)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.SaveSMSMessage(t.Context(), store.SMSMessage{DeviceID: "b", Direction: "inbound", Peer: "Sender\n\u202eOne", Body: "uncertain"}); err != nil {
		t.Fatal(err)
	}
	d := newYakSMSDispatcher(s, p)
	replayTick(t, d)
	replayTick(t, d)
	if len(p.previews) != 1 || p.previews[0][2] != "uncertain" || p.alerts != 0 || len(p.delivered) != 1 {
		t.Fatal("expected one preview for an unconfirmed write")
	}
	title := p.previews[0][1]
	if !utf8.ValidString(title) || len(title) > 256 || strings.ContainsAny(title, "\r\n\u202e") || !strings.Contains(title, "移动") || !strings.Contains(title, "Sender") {
		t.Fatal("untrusted preview title")
	}
}

func TestYakSMSPreviewRetryAfterMissingSIPAckDoesNotResendSIP(t *testing.T) {
	s, p := newYakSMSFixture(t)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, s, cfg)
	p.online["b"] = true
	p.failure = endpoint.ErrMessageUnconfirmed
	p.onPreview = func() error { return errors.New("relay temporarily down") }
	d := newYakSMSDispatcher(s, p)
	last := saveReplaySMS(t, s, "b", "uncertain")
	if err := d.tick(t.Context()); err == nil {
		t.Fatal("expected failure")
	}
	p.onPreview = nil
	p.failure = nil
	d = newYakSMSDispatcher(s, p)
	d.cursor = last
	replayTick(t, d)
	replayTick(t, d)
	if len(p.previews) != 2 || len(p.delivered) != 1 || p.alerts != 0 {
		t.Fatal("APNs retry lost or resent over SIP")
	}
	if n, err := s.store.YakSMSPendingCount(t.Context()); err != nil || n != 0 {
		t.Fatal("claimed alert still pending")
	}
}

func TestYakSMSPreviewFailureDoesNotBlockAnotherCard(t *testing.T) {
	s, p := newYakSMSFixture(t)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PreviewBody = true
	saveReplayPolicy(t, s, cfg)
	p.online["c"] = false
	p.onPreview = func() error {
		if len(p.previews) == 1 {
			return errors.New("rejected")
		}
		return nil
	}
	d := newYakSMSDispatcher(s, p)
	saveReplaySMS(t, s, "b", "first")
	saveReplaySMS(t, s, "c", "second")
	if err := d.tick(t.Context()); err == nil || len(p.previews) != 2 || p.previews[1][0] != "1003" {
		t.Fatal("failed preview blocked other account")
	}
	d.nextAlert = time.Time{}
	replayTick(t, d)
	if len(p.previews) != 3 || p.previews[2][0] != "1002" {
		t.Fatal("retried wrong card")
	}
}
