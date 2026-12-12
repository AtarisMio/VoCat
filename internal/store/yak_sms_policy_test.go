package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestYakSMSReplayPolicyPersistence(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vocat.db")
	db := openTestStore(t, path)
	defaults := YakSMSReplayPolicy{AutoReplay: true, RetentionDays: 7, PerDeviceLimit: 200, PollSeconds: 2, BatchSize: 8}
	if got, err := db.YakSMSReplayPolicy(ctx); err != nil || got != defaults || DefaultYakSMSReplayPolicy() != defaults {
		t.Fatalf("default replay policy = %+v, err = %v", got, err)
	}
	if count, err := db.YakSMSPendingCount(ctx); err != nil || count != 0 {
		t.Fatalf("pending before queue setup = %d, err = %v", count, err)
	}
	var tables int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'yak_sms_queue'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("read unexpectedly initialized queue: %d, %v", tables, err)
	}
	const unrelated = "other.setting"
	if err := db.UpsertAppSetting(ctx, AppSetting{Key: unrelated, Value: json.RawMessage(`{"revision":"unrelated"}`)}); err != nil {
		t.Fatal(err)
	}
	p := YakSMSReplayPolicy{AutoReplay: false, RetentionDays: 90, PerDeviceLimit: 2000, PollSeconds: 300, BatchSize: 50, RetryUnconfirmed: true}
	if err := db.SaveYakSMSReplayPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTestStore(t, path)
	if got, err := db.YakSMSReplayPolicy(ctx); err != nil || got != p {
		t.Fatalf("policy after restart = %+v, err = %v", got, err)
	}
	if got, err := db.AppSetting(ctx, unrelated); err != nil || string(got.Value) != `{"revision":"unrelated"}` {
		t.Fatalf("saving policy changed another setting: %v", err)
	}
	var decoded YakSMSReplayPolicy
	p.AutoReplay = true
	const raw = `{"auto_replay":true,"retention_days":90,"per_device_limit":2000,"poll_seconds":300,"batch_size":50,"retry_unconfirmed":true}`
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil || decoded != p {
		t.Fatalf("incorrect replay JSON fields: %+v, %v", decoded, err)
	}
}

func TestYakSMSReplayPolicyBounds(t *testing.T) {
	ctx := t.Context()
	db := openYakQueue(t, ":memory:")
	p := YakSMSReplayPolicy{RetentionDays: 1, PerDeviceLimit: 1, PollSeconds: 1, BatchSize: 1}
	if !p.Valid() || db.SaveYakSMSReplayPolicy(ctx, p) != nil {
		t.Fatal("minimum policy must be valid")
	}
	bad := p
	for field, limit := range map[*int]int{&bad.RetentionDays: 90, &bad.PerDeviceLimit: 2000, &bad.PollSeconds: 300, &bad.BatchSize: 50} {
		for _, n := range []int{0, limit + 1} {
			bad = p
			*field = n
			if bad.Valid() || db.SaveYakSMSReplayPolicy(ctx, bad) == nil {
				t.Fatalf("accepted out-of-range policy %+v", bad)
			}
			if _, err := db.PendingYakSMSWithPolicy(ctx, bad); err == nil {
				t.Fatalf("attempted to prune using invalid policy %+v", bad)
			}
		}
	}
	if got, err := db.YakSMSReplayPolicy(ctx); err != nil || got != p {
		t.Fatalf("invalid save replaced previous policy %+v: %v", got, err)
	}
	if err := db.UpsertAppSetting(ctx, AppSetting{Key: yakSMSReplayPolicyKey, Value: json.RawMessage(`{"batch_size":0}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PendingYakSMS(ctx); err == nil {
		t.Fatal("corrupt stored policy should stop queue pruning")
	}
}

func TestYakSMSQueuePolicyPrunesOnlyDuringDispatch(t *testing.T) {
	ctx := t.Context()
	db := openYakQueue(t, ":memory:")
	old := newYakRef(t, db, "a", "6001", "inbound")
	first := newYakRef(t, db, "b", "6002", "inbound")
	last := newYakRef(t, db, "b", "6002", "inbound")
	for _, ref := range []YakSMSRef{old, first, last} {
		if err := db.QueueYakSMS(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE yak_sms_queue SET queued_at = ? WHERE sms_id = ?", time.Now().Add(-8*24*time.Hour).Unix(), old.ID); err != nil {
		t.Fatal(err)
	}
	policy := DefaultYakSMSReplayPolicy()
	policy.RetentionDays, policy.PerDeviceLimit = 10, 1
	if err := db.SaveYakSMSReplayPolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if count, err := db.YakSMSPendingCount(ctx); err != nil || count != 3 {
		t.Fatalf("count before pruning = %d, err = %v", count, err)
	}
	assertYakPending(t, db, old, last)
	policy.RetentionDays = 1
	got, err := db.PendingYakSMSWithPolicy(ctx, policy)
	if err != nil || !slices.Equal(got, []YakSMSRef{last}) {
		t.Fatalf("pending after policy change = %v: %v", got, err)
	}
	if count, err := db.YakSMSPendingCount(ctx); err != nil || count != 1 {
		t.Fatalf("count after pruning = %d, err = %v", count, err)
	}
	if _, err := db.SMSMessage(ctx, old.ID); err != nil {
		t.Fatalf("pruning queue affected inbox: %v", err)
	}
}

func TestYakSMSUpgradeAndRetryClaimSurviveRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vocat.db")
	db := openTestStore(t, path)
	// Simulate the original queue in a pre-policy installation.
	if _, err := db.db.ExecContext(ctx, `CREATE TABLE yak_sms_queue (
        sms_id INTEGER PRIMARY KEY REFERENCES sms_messages(id) ON DELETE CASCADE,
        device_id TEXT NOT NULL, extension TEXT NOT NULL, revision TEXT NOT NULL,
        alerted INTEGER NOT NULL CHECK (alerted IN (0,1)), queued_at INTEGER NOT NULL
    )`); err != nil {
		t.Fatal(err)
	}
	ref := newYakRef(t, db, "a", "6001", "inbound")
	if _, err := db.db.ExecContext(ctx, `INSERT INTO yak_sms_queue (sms_id,device_id,extension,revision,alerted,queued_at)
        VALUES (?,?,?,?,0,?)`, ref.ID, ref.DeviceID, ref.Extension, ref.Revision, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if count, err := db.YakSMSPendingCount(ctx); err != nil || count != 1 {
		t.Fatalf("legacy queue count = %d: %v", count, err)
	}
	if err := db.EnsureYakSMSQueue(ctx); err != nil {
		t.Fatal(err)
	}
	assertYakPending(t, db, ref)
	ns := time.Now().UnixNano()
	if err := db.ClaimYakSMSRetry(ctx, ref.ID, ns); !errors.Is(err, ErrNotFound) {
		t.Fatal("claimed an ordinary SMS", err)
	}
	if err := db.MarkYakSMSUnconfirmed(ctx, ref.ID, ns); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkYakSMSUnconfirmed(ctx, ref.ID, ns+1); err != nil {
		t.Fatal(err)
	}
	ref.RetryAfterNS = ns
	assertYakPending(t, db, ref)
	if err := db.ClaimYakSMSRetry(ctx, ref.ID, ns+1); !errors.Is(err, ErrNotFound) {
		t.Fatal("claimed the wrong delivery", err)
	}
	if err := db.ClaimYakSMSRetry(ctx, ref.ID, ns); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkYakSMSUnconfirmed(ctx, ref.ID, ns+2); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openYakQueue(t, path)
	ref.RetryAfterNS = -1
	assertYakPending(t, db, ref)
	if err := db.ClaimYakSMSRetry(ctx, ref.ID, ns); !errors.Is(err, ErrNotFound) {
		t.Fatal("reclaimed an in-flight retry", err)
	}
	if err := db.ReleaseYakSMSRetry(ctx, ref.ID, ns); err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseYakSMSRetry(ctx, ref.ID, ns+1); !errors.Is(err, ErrNotFound) {
		t.Fatal("released a non-claimed retry", err)
	}
	ref.RetryAfterNS = ns
	assertYakPending(t, db, ref)
	if err := db.RemoveYakSMS(ctx, ref.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkYakSMSUnconfirmed(ctx, ref.ID, ns); err != nil {
		t.Fatal("marking a deleted entry should be harmless", err)
	}
	ref.RetryAfterNS = 0
	if err := db.QueueYakSMS(ctx, ref); err != nil {
		t.Fatal(err)
	}
	assertYakPending(t, db, ref)
}

func TestYakSMSQueueOneRetryClaimant(t *testing.T) {
	ctx := t.Context()
	db := openYakQueue(t, ":memory:")
	ref := newYakRef(t, db, "a", "6001", "inbound")
	if err := db.QueueYakSMS(ctx, ref); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{0, -1} {
		if db.MarkYakSMSUnconfirmed(ctx, ref.ID, n) == nil || db.ClaimYakSMSRetry(ctx, ref.ID, n) == nil || db.ReleaseYakSMSRetry(ctx, ref.ID, n) == nil {
			t.Fatal("accepted non-positive timestamp")
		}
	}
	ns := time.Now().UnixNano()
	if err := db.MarkYakSMSUnconfirmed(ctx, ref.ID, ns); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- db.ClaimYakSMSRetry(ctx, ref.ID, ns) }()
	}
	won := 0
	for range cap(results) {
		if err := <-results; err == nil {
			won++
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if won != 1 {
		t.Fatalf("got %d successful retry claims, want 1", won)
	}
}
