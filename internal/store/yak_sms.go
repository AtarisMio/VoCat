package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// YakSMSRef binds an inbound SMS to its original delivery route. The sender
// and content stay in sms_messages and must be read there before delivery.
type YakSMSRef struct {
	ID        int64
	DeviceID  string
	Extension string
	Revision  string
	Alerted   bool
	// Unix nanoseconds of the first unconfirmed attempt. A retry is only
	// eligible on a newer registration. Zero means new, -1 forbids any further SIP write.
	RetryAfterNS int64
	// A durable recipient snapshot. Contains opaque subscription IDs only.
	AlertTargets string
	AlertOnline  bool
}

// EnsureYakSMSQueue is opt-in. Keep the main schema version unchanged so
// older installations can still open this database after a rollback.
func (s *Store) EnsureYakSMSQueue(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS yak_sms_queue (
		sms_id INTEGER PRIMARY KEY REFERENCES sms_messages(id) ON DELETE CASCADE,
		device_id TEXT NOT NULL,
		extension TEXT NOT NULL,
		revision TEXT NOT NULL,
		alerted INTEGER NOT NULL CHECK (alerted IN (0, 1)),
		queued_at INTEGER NOT NULL
	)`)
	if err != nil {
		return fmt.Errorf("create Yak SMS queue: %w", err)
	}
	// The original queue can be opened by older binaries unchanged. Removing
	// its reference also discards the per-message retry state.
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS yak_sms_unconfirmed (
		sms_id INTEGER PRIMARY KEY REFERENCES yak_sms_queue(sms_id) ON DELETE CASCADE,
		retry_after_ns INTEGER NOT NULL CHECK (retry_after_ns = -1 OR retry_after_ns > 0)
	)`); err != nil {
		return fmt.Errorf("create Yak SMS retry state: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS yak_sms_alert_targets(
  sms_id INTEGER PRIMARY KEY REFERENCES yak_sms_queue(sms_id) ON DELETE CASCADE,
  targets TEXT NOT NULL, alert_online INTEGER NOT NULL CHECK (alert_online IN (0,1))
 )`); err != nil {
		return fmt.Errorf("create Yak SMS alert targets: %w", err)
	}
	return nil
}

// UpdateYakTargets checkpoints accepted alerts separately for each receiver.
func (s *Store) UpdateYakTargets(ctx context.Context, id int64, targets string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE yak_sms_alert_targets SET targets=? WHERE sms_id=?`, targets, id)
	return err
}

// YakSMSPendingCount never initializes or prunes the queue while reading settings.
func (s *Store) YakSMSPendingCount(ctx context.Context) (int, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type='table' AND name='yak_sms_queue'
	)`).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM yak_sms_queue`).Scan(&count)
	return count, err
}

// QueueYakSMS atomically checks the source SMS. A repeated enqueue for the
// same owner preserves the first route, alert state and expiry. The no-op
// conflict update lets RowsAffected distinguish a retry from an invalid source.
func (s *Store) QueueYakSMS(ctx context.Context, ref YakSMSRef) error {
	if ref.ID <= 0 || strings.TrimSpace(ref.DeviceID) == "" || strings.TrimSpace(ref.Revision) == "" ||
		len(ref.Extension) == 0 || len(ref.Extension) > 16 || strings.Trim(ref.Extension, "0123456789") != "" {
		return errors.New("invalid Yak SMS reference")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
  INSERT INTO yak_sms_queue (sms_id, device_id, extension, revision, alerted, queued_at)
		SELECT id, device_id, ?, ?, ?, ?
		FROM sms_messages
		WHERE id = ? AND device_id = ? AND direction IN ('inbound', 'received')
		ON CONFLICT(sms_id) DO UPDATE SET sms_id = excluded.sms_id
		WHERE yak_sms_queue.device_id = excluded.device_id`,
		ref.Extension, ref.Revision, boolInt(ref.Alerted), time.Now().Unix(), ref.ID, ref.DeviceID)
	if err != nil {
		return fmt.Errorf("queue Yak SMS: %w", err)
	}
	if err := requireAffected(result); err != nil {
		return err
	}
	if ref.AlertTargets != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO yak_sms_alert_targets(sms_id, targets, alert_online) VALUES (?,?,?) ON CONFLICT(sms_id) DO NOTHING`, ref.ID, ref.AlertTargets, boolInt(ref.AlertOnline)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) PendingYakSMS(ctx context.Context) ([]YakSMSRef, error) {
	p, err := s.YakSMSReplayPolicy(ctx)
	if err != nil {
		return nil, err
	}
	return s.PendingYakSMSWithPolicy(ctx, p)
}

// PendingYakSMSWithPolicy prunes stale or reassigned sources before applying
// each device's quota, then returns the survivors in durable id order.
func (s *Store) PendingYakSMSWithPolicy(ctx context.Context, p YakSMSReplayPolicy) ([]YakSMSRef, error) {
	if !p.Valid() {
		return nil, errInvalidYakSMSReplayPolicy
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		WITH eligible AS (
			SELECT q.sms_id, ROW_NUMBER() OVER (PARTITION BY q.device_id ORDER BY q.sms_id DESC) AS position
			FROM yak_sms_queue q
			JOIN sms_messages m ON m.id = q.sms_id AND m.device_id = q.device_id
			WHERE m.direction IN ('inbound', 'received') AND q.queued_at >= ?
		)
		DELETE FROM yak_sms_queue WHERE sms_id NOT IN (
			SELECT sms_id FROM eligible WHERE position <= ?
		)`, time.Now().Add(-time.Duration(p.RetentionDays)*24*time.Hour).Unix(), p.PerDeviceLimit); err != nil {
		return nil, fmt.Errorf("prune Yak SMS queue: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT q.sms_id, q.device_id, q.extension, q.revision, q.alerted, COALESCE(u.retry_after_ns,0), COALESCE(t.targets,''), COALESCE(t.alert_online,0)
		FROM yak_sms_queue q LEFT JOIN yak_sms_unconfirmed u ON u.sms_id=q.sms_id LEFT JOIN yak_sms_alert_targets t ON t.sms_id=q.sms_id
		ORDER BY q.sms_id`)
	if err != nil {
		return nil, fmt.Errorf("query Yak SMS queue: %w", err)
	}
	defer rows.Close()
	var refs []YakSMSRef
	for rows.Next() {
		var ref YakSMSRef
		if err := rows.Scan(&ref.ID, &ref.DeviceID, &ref.Extension, &ref.Revision, &ref.Alerted, &ref.RetryAfterNS, &ref.AlertTargets, &ref.AlertOnline); err != nil {
			return nil, fmt.Errorf("scan Yak SMS reference: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return refs, nil
}

func (s *Store) MarkYakSMSAlerted(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE yak_sms_queue SET alerted = 1 WHERE sms_id = ?`, id)
	return err
}

// MarkYakSMSUnconfirmed keeps the original timestamp, even after a claim.
// An SMS concurrently deleted from the inbox must not be re-created.
func (s *Store) MarkYakSMSUnconfirmed(ctx context.Context, id, afterNS int64) error {
	if afterNS <= 0 {
		return errors.New("invalid Yak SMS attempt timestamp")
	}
	return s.recordYakSMSAttempt(ctx, id, afterNS)
}

// A missing SIP receipt need not lose the alert during an APNs outage.
// The consumed retry marker prevents another SIP write even after restart.
func (s *Store) MarkYakSMSAlertOnly(ctx context.Context, id int64) error {
	return s.recordYakSMSAttempt(ctx, id, -1)
}

func (s *Store) recordYakSMSAttempt(ctx context.Context, id, afterNS int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO yak_sms_unconfirmed (sms_id,retry_after_ns)
		SELECT sms_id, ? FROM yak_sms_queue WHERE sms_id = ?
		ON CONFLICT(sms_id) DO NOTHING`, afterNS, id)
	return err
}

// ClaimYakSMSRetry reserves the only retry before any bytes are written. A
// crash after this point must not make this retry available again.
func (s *Store) ClaimYakSMSRetry(ctx context.Context, id, afterNS int64) error {
	if afterNS <= 0 {
		return ErrNotFound
	}
	return s.transitionYakSMSRetry(ctx, id, afterNS, -1)
}

// ReleaseYakSMSRetry restores eligibility only after a safe-to-retry result.
func (s *Store) ReleaseYakSMSRetry(ctx context.Context, id, afterNS int64) error {
	if afterNS <= 0 {
		return ErrNotFound
	}
	return s.transitionYakSMSRetry(ctx, id, -1, afterNS)
}

func (s *Store) transitionYakSMSRetry(ctx context.Context, id, from, to int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE yak_sms_unconfirmed SET retry_after_ns = ?
		WHERE sms_id = ? AND retry_after_ns = ?`, to, id, from)
	if err != nil {
		return err
	}
	return requireAffected(result)
}

func (s *Store) RemoveYakSMS(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM yak_sms_queue WHERE sms_id = ?`, id)
	return err
}
