package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openYakQueue(t *testing.T, path string) *Store {
	t.Helper()
	db := openTestStore(t, path)
	if err := db.EnsureYakSMSQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func newYakRef(t *testing.T, db *Store, device, extension, direction string) YakSMSRef {
	t.Helper()
	m, err := db.SaveSMSMessage(t.Context(), SMSMessage{
		DeviceID: device, Direction: direction, Peer: "12345", Body: "same sender and body",
	})
	if err != nil {
		t.Fatal(err)
	}
	return YakSMSRef{ID: m.ID, DeviceID: device, Extension: extension, Revision: "v1"}
}

func assertYakPending(t *testing.T, db *Store, want ...YakSMSRef) {
	t.Helper()
	got, err := db.PendingYakSMS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pending Yak SMS refs = %v, want %v", got, want)
	}
}

func TestYakSMSQueuePreservesOriginalRouteAcrossRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vocat.db")
	db := openYakQueue(t, path)
	a := newYakRef(t, db, "a", "6001", "inbound")
	b := newYakRef(t, db, "b", "6002", "received")
	c := newYakRef(t, db, "c", "6003", "inbound")
	for _, ref := range []YakSMSRef{c, b, a} {
		if err := db.QueueYakSMS(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MarkYakSMSAlerted(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	b.Alerted = true
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openYakQueue(t, path)
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d, err = %v", version, err)
	}
	retry := b
	retry.Extension, retry.Revision, retry.Alerted = "6001", "v2", false
	if err := db.QueueYakSMS(ctx, retry); err != nil {
		t.Fatal(err)
	}
	assertYakPending(t, db, a, b, c)
	if err := db.RemoveYakSMS(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	assertYakPending(t, db, a, c)
	if _, err := db.SMSMessage(ctx, b.ID); err != nil {
		t.Fatalf("removing a queue entry affected its source SMS: %v", err)
	}
}

func TestYakSMSQueueRejectsInvalidReferences(t *testing.T) {
	db := openYakQueue(t, ":memory:")
	ref := newYakRef(t, db, "a", "6001", "inbound")
	invalid := []YakSMSRef{
		newYakRef(t, db, "a", "6001", "outbound"),
		newYakRef(t, db, "a", "6001", "sent"),
		{ID: ref.ID, DeviceID: "b", Extension: "6002", Revision: "v1"},
		{ID: 999, DeviceID: "a", Extension: "6001", Revision: "v1"},
	}
	for _, bad := range invalid {
		if err := db.QueueYakSMS(t.Context(), bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("invalid source %+v: %v", bad, err)
		}
	}
	for _, ext := range []string{"", "6001x", "12345678901234567"} {
		bad := ref
		bad.Extension = ext
		if err := db.QueueYakSMS(t.Context(), bad); err == nil {
			t.Fatal("accepted an invalid extension")
		}
	}
	ref.Revision = ""
	if err := db.QueueYakSMS(t.Context(), ref); err == nil {
		t.Fatal("accepted a missing revision")
	}
	assertYakPending(t, db)
}

func TestYakSMSQueuePrunesStaleReferencesBeforeApplyingPerDeviceLimit(t *testing.T) {
	ctx := t.Context()
	db := openYakQueue(t, ":memory:")
	enqueue := func(device, extension string) YakSMSRef {
		ref := newYakRef(t, db, device, extension, "inbound")
		if err := db.QueueYakSMS(ctx, ref); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	quiet := enqueue("a", "6001")
	enqueue("b", "6002")
	want := []YakSMSRef{quiet}
	for range 200 {
		want = append(want, enqueue("b", "6002"))
	}
	expired := enqueue("b", "6002")
	if _, err := db.db.ExecContext(ctx, "UPDATE yak_sms_queue SET queued_at = ? WHERE sms_id = ?",
		time.Now().Add(-8*24*time.Hour).Unix(), expired.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueYakSMS(ctx, expired); err != nil {
		t.Fatal(err)
	}
	deleted := enqueue("b", "6002")
	if err := db.DeleteSMSMessage(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []SMSMessage{
		{DeviceID: "c", Direction: "inbound"},
		{DeviceID: "b", Direction: "sent"},
	} {
		ref := enqueue("b", "6002")
		changed.ID, changed.Peer = ref.ID, "12345"
		if _, err := db.SaveSMSMessage(ctx, changed); err != nil {
			t.Fatal(err)
		}
	}
	assertYakPending(t, db, want...)
	var count int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM yak_sms_queue").Scan(&count); err != nil || count != len(want) {
		t.Fatalf("queue has %d rows after pruning, err = %v", count, err)
	}
}
