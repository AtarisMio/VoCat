package server

import (
	"bytes"
	"encoding/json"
	"net/http"

	"vocat/internal/store"
)

func (s *Server) handleYakReplaySettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !s.requireYakPushSession(w, r) {
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "yak_replay_unavailable", "YakPhone replay storage is unavailable")
		return
	}

	ctx := r.Context()
	var raw json.RawMessage
	if r.Method == http.MethodPut {
		if s.decodeJSON(w, r, &raw) != nil {
			writeError(w, http.StatusBadRequest, "invalid_yak_replay_settings", "invalid YakPhone replay settings")
			return
		}
		s.yakSMSPolicyMu.Lock()
		defer s.yakSMSPolicyMu.Unlock()
	}
	policy, err := s.store.YakSMSReplayPolicy(ctx)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if r.Method == http.MethodPut {
		if !decodeYakReplayPolicy(raw, &policy) {
			writeError(w, http.StatusBadRequest, "invalid_yak_replay_settings", "invalid YakPhone replay settings")
			return
		}
		if err := s.store.SaveYakSMSReplayPolicy(ctx, policy); err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.wakeYakSMSReplay()
	}
	pending, err := s.store.YakSMSPendingCount(ctx)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	view := struct {
		store.YakSMSReplayPolicy
		PendingCount int `json:"pending_count"`
	}{policy, pending}
	writeJSON(w, http.StatusOK, map[string]any{"data": view})
}

// decodeYakReplayPolicy consumes a single JSON value validated by decodeJSON.
// Require each exact key once. A normal struct decoder accepts case variants,
// duplicate keys and null booleans as if they were valid policy changes.
func decodeYakReplayPolicy(raw json.RawMessage, policy *store.YakSMSReplayPolicy) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	var autoReplay, retryUnconfirmed *bool
	// A pre-preview client may omit this field. Preserve the saved choice.
	preview := &policy.PreviewBody
	policy.RetentionDays, policy.PerDeviceLimit, policy.PollSeconds, policy.BatchSize = 0, 0, 0, 0
	fields := map[string]any{
		"auto_replay":       &autoReplay,
		"retention_days":    &policy.RetentionDays,
		"per_device_limit":  &policy.PerDeviceLimit,
		"poll_seconds":      &policy.PollSeconds,
		"batch_size":        &policy.BatchSize,
		"retry_unconfirmed": &retryUnconfirmed,
		"preview_body":      &preview,
	}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[name] == nil || dec.Decode(fields[name]) != nil {
			return false
		}
		delete(fields, name)
	}
	delete(fields, "preview_body")
	if len(fields) != 0 || autoReplay == nil || retryUnconfirmed == nil || preview == nil {
		return false
	}
	policy.AutoReplay, policy.RetryUnconfirmed, policy.PreviewBody = *autoReplay, *retryUnconfirmed, *preview
	return policy.Valid()
}
