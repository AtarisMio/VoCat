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
	return nil
}

// QueueYakSMS atomically checks the source SMS. A repeated enqueue for the
// same owner preserves the first route, alert state and expiry. The no-op
// conflict update lets RowsAffected distinguish a retry from an invalid source.
func (s *Store) QueueYakSMS(ctx context.Context, ref YakSMSRef) error {
	if ref.ID <= 0 || strings.TrimSpace(ref.DeviceID) == "" || strings.TrimSpace(ref.Revision) == "" ||
		len(ref.Extension) == 0 || len(ref.Extension) > 16 || strings.Trim(ref.Extension, "0123456789") != "" {
		return errors.New("invalid Yak SMS reference")
	}
	result, err := s.db.ExecContext(ctx, `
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
	return requireAffected(result)
}

// PendingYakSMS prunes stale or reassigned sources before applying each
// device's quota, then returns the surviving references in durable id order.
func (s *Store) PendingYakSMS(ctx context.Context) ([]YakSMSRef, error) {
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
			SELECT sms_id FROM eligible WHERE position <= 200
		)`, time.Now().Add(-7*24*time.Hour).Unix()); err != nil {
		return nil, fmt.Errorf("prune Yak SMS queue: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT sms_id, device_id, extension, revision, alerted FROM yak_sms_queue ORDER BY sms_id`)
	if err != nil {
		return nil, fmt.Errorf("query Yak SMS queue: %w", err)
	}
	defer rows.Close()
	var refs []YakSMSRef
	for rows.Next() {
		var ref YakSMSRef
		if err := rows.Scan(&ref.ID, &ref.DeviceID, &ref.Extension, &ref.Revision, &ref.Alerted); err != nil {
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

func (s *Store) RemoveYakSMS(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM yak_sms_queue WHERE sms_id = ?`, id)
	return err
}
