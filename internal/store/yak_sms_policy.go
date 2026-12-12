package store

import (
	"context"
	"encoding/json"
	"errors"
)

// Delivery policy is independent of Yak push credentials and their revision.
const yakSMSReplayPolicyKey = "yak.sms_replay_policy"

type YakSMSReplayPolicy struct {
	AutoReplay       bool `json:"auto_replay"`
	RetentionDays    int  `json:"retention_days"`
	PerDeviceLimit   int  `json:"per_device_limit"`
	PollSeconds      int  `json:"poll_seconds"`
	BatchSize        int  `json:"batch_size"`
	RetryUnconfirmed bool `json:"retry_unconfirmed"`
	PreviewBody      bool `json:"preview_body"`
	previewAfterID   int64
}

// Record the moment of opt-in using the monotonic SMS ID. Never preview
// older SMS, even if a relay outage left them without a generic reminder.
// Keep this internal cursor out of the HTTP API.
type storedYakSMSPolicy struct {
	YakSMSReplayPolicy
	PreviewAfterID int64 `json:"preview_after_id,omitempty"`
}

func (p YakSMSReplayPolicy) AllowsPreview(id int64) bool {
	return p.PreviewBody && id > p.previewAfterID
}

func DefaultYakSMSReplayPolicy() YakSMSReplayPolicy {
	return YakSMSReplayPolicy{
		AutoReplay: true, RetentionDays: 7, PerDeviceLimit: 200, PollSeconds: 2, BatchSize: 8,
	}
}

func (p YakSMSReplayPolicy) Valid() bool {
	return p.RetentionDays >= 1 && p.RetentionDays <= 90 &&
		p.PerDeviceLimit >= 1 && p.PerDeviceLimit <= 2000 &&
		p.PollSeconds >= 1 && p.PollSeconds <= 300 &&
		p.BatchSize >= 1 && p.BatchSize <= 50
}

var errInvalidYakSMSReplayPolicy = errors.New("invalid Yak SMS replay policy")

func (s *Store) YakSMSReplayPolicy(ctx context.Context) (YakSMSReplayPolicy, error) {
	return readYakSMSPolicy(ctx, s.db)
}

func readYakSMSPolicy(ctx context.Context, db contextQueryExecer) (YakSMSReplayPolicy, error) {
	setting, err := appSetting(db.QueryRowContext(ctx, appSettingSelect+` WHERE key = ?`, yakSMSReplayPolicyKey))
	if errors.Is(err, ErrNotFound) {
		return DefaultYakSMSReplayPolicy(), nil
	}
	if err != nil {
		return YakSMSReplayPolicy{}, err
	}
	var policy storedYakSMSPolicy
	if err := json.Unmarshal(setting.Value, &policy); err != nil || !policy.Valid() || policy.PreviewAfterID < 0 {
		return YakSMSReplayPolicy{}, errInvalidYakSMSReplayPolicy
	}
	policy.previewAfterID = policy.PreviewAfterID
	return policy.YakSMSReplayPolicy, nil
}

func (s *Store) SaveYakSMSReplayPolicy(ctx context.Context, p YakSMSReplayPolicy) error {
	if !p.Valid() {
		return errInvalidYakSMSReplayPolicy
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	saved := storedYakSMSPolicy{YakSMSReplayPolicy: p}
	if p.PreviewBody {
		current, err := readYakSMSPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if current.PreviewBody {
			saved.PreviewAfterID = current.previewAfterID
		} else if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM sms_messages`).Scan(&saved.PreviewAfterID); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if err := upsertAppSetting(ctx, tx, AppSetting{Key: yakSMSReplayPolicyKey, Value: raw}); err != nil {
		return err
	}
	return tx.Commit()
}
