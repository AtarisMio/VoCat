package server

import (
	"context"
	"testing"
	"time"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

func saveReplaySMS(t *testing.T, s *Server, device, body string) int64 {
	t.Helper()
	msg, err := s.store.SaveSMSMessage(t.Context(), store.SMSMessage{DeviceID: device, Peer: "Example", Body: body, Direction: "inbound"})
	if err != nil {
		t.Fatal(err)
	}
	return msg.ID
}

func replayTick(t *testing.T, d *yakSMSDispatcher) {
	t.Helper()
	if err := d.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func saveReplayPolicy(t *testing.T, s *Server, p store.YakSMSReplayPolicy) {
	t.Helper()
	if err := s.store.SaveYakSMSReplayPolicy(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

func TestYakSMSReplayCanPauseWithoutStoppingLiveMessages(t *testing.T) {
	s, p := newYakSMSFixture(t)
	d := newYakSMSDispatcher(s, p)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.AutoReplay = false
	cfg.BatchSize = 1
	cfg.PollSeconds = 180
	saveReplayPolicy(t, s, cfg)
	saveReplaySMS(t, s, "b", "offline 1")
	saveReplaySMS(t, s, "b", "offline 2")
	replayTick(t, d)
	if d.interval() != 180*time.Second || len(p.delivered) != 0 || p.alerts != 1 {
		t.Fatal("pause affected reminders or polling")
	}
	p.online["b"] = true
	saveReplaySMS(t, s, "b", "live 1")
	saveReplaySMS(t, s, "b", "live 2")
	replayTick(t, d)
	replayTick(t, d)
	if len(p.delivered) != 2 || p.delivered[0][2] != "live 1" || p.delivered[1][2] != "live 2" || p.alerts != 1 {
		t.Fatalf("unexpected pause behavior %+v", p)
	}
	cfg.AutoReplay = true
	cfg.PollSeconds = 3
	saveReplayPolicy(t, s, cfg)
	replayTick(t, d)
	if d.interval() != 3*time.Second || len(p.delivered) != 3 || p.delivered[2][2] != "offline 1" {
		t.Fatal("live batch settings not applied")
	}
	replayTick(t, d)
	if len(p.delivered) != 4 || p.delivered[3][2] != "offline 2" || p.alerts != 1 {
		t.Fatal("backlog lost or alerted twice")
	}
}

func TestYakSMSReplayLimitDoesNotPruneLiveBurst(t *testing.T) {
	s, p := newYakSMSFixture(t)
	d := newYakSMSDispatcher(s, p)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.PerDeviceLimit = 1
	saveReplayPolicy(t, s, cfg)
	for _, id := range []string{"a", "b"} {
		saveReplaySMS(t, s, id, "first")
		saveReplaySMS(t, s, id, "last")
	}
	replayTick(t, d)
	if len(p.delivered) != 2 || p.delivered[0][2] != "first" || p.delivered[1][2] != "last" {
		t.Fatal("new online messages were pruned")
	}
	if n, err := s.store.YakSMSPendingCount(t.Context()); err != nil || n != 1 {
		t.Fatal("offline quota not enforced", n, err)
	}
	p.online["b"] = true
	replayTick(t, d)
	if len(p.delivered) != 3 || p.delivered[2][2] != "last" || p.delivered[2][0] != "1002" {
		t.Fatal("wrong row replayed")
	}
}

func TestYakSMSReplayUnconfirmedRequiresNewRegistrationAndOnlyRetriesOnce(t *testing.T) {
	s, p := newYakSMSFixture(t)
	ctx := t.Context()
	d := newYakSMSDispatcher(s, p)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.RetryUnconfirmed = true
	saveReplayPolicy(t, s, cfg)
	p.online["b"] = true
	p.registeredAt = time.Now().Add(-time.Minute)
	p.failure = endpoint.ErrMessageUnconfirmed
	id := saveReplaySMS(t, s, "b", "only once")
	replayTick(t, d)
	refs, err := s.store.PendingYakSMS(ctx)
	if err != nil || len(refs) != 1 || refs[0].RetryAfterNS <= 0 || !refs[0].Alerted {
		t.Fatal("missing retry guard", err)
	}
	d = newYakSMSDispatcher(s, p)
	d.cursor = id
	replayTick(t, d)
	if len(p.delivered) != 1 {
		t.Fatal("retried on same registration after restart")
	}
	p.registeredAt = time.Now().Add(time.Second)
	p.failure = endpoint.ErrMessageOffline
	replayTick(t, d)
	if len(p.delivered) != 2 {
		t.Fatal("expected pre-write check")
	}
	p.failure = endpoint.ErrMessageUnconfirmed
	replayTick(t, d)
	p.registeredAt = p.registeredAt.Add(time.Minute)
	replayTick(t, d)
	if len(p.delivered) != 3 || p.alerts != 1 {
		t.Fatal("lost or repeated a retry", p)
	}
	if n, err := s.store.YakSMSPendingCount(ctx); err != nil || n != 0 {
		t.Fatal("stale retry", n, err)
	}
}

func TestYakSMSReplayNeverResendsClaimedOrReassignedMessage(t *testing.T) {
	for _, mode := range []string{"crash", "reassigned", "opt-out"} {
		t.Run(mode, func(t *testing.T) {
			s, p := newYakSMSFixture(t)
			ctx := t.Context()
			cfg := store.DefaultYakSMSReplayPolicy()
			cfg.RetryUnconfirmed = true
			saveReplayPolicy(t, s, cfg)
			p.online["b"] = true
			p.failure = endpoint.ErrMessageUnconfirmed
			id := saveReplaySMS(t, s, "b", "private")
			replayTick(t, newYakSMSDispatcher(s, p))
			refs, err := s.store.PendingYakSMS(ctx)
			if err != nil || len(refs) != 1 {
				t.Fatal(err)
			}
			switch mode {
			case "crash":
				if err := s.store.ClaimYakSMSRetry(ctx, id, refs[0].RetryAfterNS); err != nil {
					t.Fatal(err)
				}
			case "reassigned":
				p.extensions["b"] = "9999"
			case "opt-out":
				cfg.RetryUnconfirmed = false
				saveReplayPolicy(t, s, cfg)
			}
			d := newYakSMSDispatcher(s, p)
			d.cursor = id
			p.registeredAt = time.Now().Add(time.Minute)
			p.failure = nil
			replayTick(t, d)
			if len(p.delivered) != 1 {
				t.Fatal("unsafe replay")
			}
		})
	}
}

func TestYakSMSReplayChangesWakeLongPoll(t *testing.T) {
	s, _ := newYakSMSFixture(t)
	s.yakSMSReplayWake = make(chan struct{}, 1)
	s.wakeYakSMSReplay()
	s.wakeYakSMSReplay()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if !s.waitYakSMS(ctx, 300*time.Second, nil) || ctx.Err() != nil {
		t.Fatal("failed to apply new policy promptly")
	}
	inserted := make(chan struct{})
	close(inserted)
	if !s.waitYakSMS(ctx, 300*time.Second, inserted) || ctx.Err() != nil {
		t.Fatal("new SMS delayed by poll interval")
	}
}

func TestYakSMSReplayFreshRegistrationCanRecoverImmediately(t *testing.T) {
	s, p := newYakSMSFixture(t)
	ctx := t.Context()
	d := newYakSMSDispatcher(s, p)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.RetryUnconfirmed = true
	saveReplayPolicy(t, s, cfg)
	p.online["b"] = true
	p.registeredAt = time.Now().Add(-time.Minute)
	p.failure = endpoint.ErrMessageUnconfirmed
	saveReplaySMS(t, s, "b", "only once")
	replayTick(t, d)
	p.failure = nil
	replayTick(t, d)
	if len(p.delivered) != 1 {
		t.Fatal("replayed on the old transport")
	}
	p.registeredAt = time.Now().Add(time.Second)
	replayTick(t, d)
	if len(p.delivered) != 2 || p.alerts != 1 {
		t.Fatal("new transport still blocked")
	}
	if n, err := s.store.YakSMSPendingCount(ctx); err != nil || n != 0 {
		t.Fatal("retry remained pending")
	}
}

func TestYakSMSReplayKeepsQueueOrderWhenNewSMSArrives(t *testing.T) {
	s, p := newYakSMSFixture(t)
	d := newYakSMSDispatcher(s, p)
	cfg := store.DefaultYakSMSReplayPolicy()
	cfg.BatchSize = 1
	saveReplayPolicy(t, s, cfg)
	saveReplaySMS(t, s, "b", "older")
	saveReplaySMS(t, s, "b", "second")
	replayTick(t, d)
	p.online["b"] = true
	saveReplaySMS(t, s, "b", "latest")
	saveReplaySMS(t, s, "c", "unrelated")
	replayTick(t, d)
	replayTick(t, d)
	replayTick(t, d)
	if len(p.delivered) != 4 {
		t.Fatal("wrong delivery count")
	}
	for i, want := range []string{"older", "unrelated", "second", "latest"} {
		if p.delivered[i][2] != want {
			t.Fatal("new SMS overtook backlog or unrelated device blocked")
		}
	}
}
