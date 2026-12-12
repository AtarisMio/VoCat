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
	setting, err := s.AppSetting(ctx, yakSMSReplayPolicyKey)
	if errors.Is(err, ErrNotFound) {
		return DefaultYakSMSReplayPolicy(), nil
	}
	if err != nil {
		return YakSMSReplayPolicy{}, err
	}
	var policy YakSMSReplayPolicy
	if err := json.Unmarshal(setting.Value, &policy); err != nil || !policy.Valid() {
		return YakSMSReplayPolicy{}, errInvalidYakSMSReplayPolicy
	}
	return policy, nil
}

func (s *Store) SaveYakSMSReplayPolicy(ctx context.Context, p YakSMSReplayPolicy) error {
	if !p.Valid() {
		return errInvalidYakSMSReplayPolicy
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.UpsertAppSetting(ctx, AppSetting{Key: yakSMSReplayPolicyKey, Value: raw})
}
