package loghub

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestHubHistoryFiltersAndBounds(t *testing.T) {
	hub := New(slog.NewTextHandler(io.Discard, nil), 100)
	logger := slog.New(hub)
	logger.Debug("hidden")
	logger.Info("modem ready", "device", "ec20")
	logger.Warn("retry", "device", "ec20")

	history := hub.History(10, slog.LevelInfo, "ec20")
	if len(history) != 2 {
		t.Fatalf("History() length = %d, want 2", len(history))
	}
	if history[0].Message != "modem ready" || history[1].Message != "retry" {
		t.Fatalf("History() = %#v", history)
	}
	history[0].Fields["device"] = "changed"
	again := hub.History(10, slog.LevelInfo, "")
	if again[0].Fields["device"] != "ec20" {
		t.Fatal("History() exposed mutable internal fields")
	}
}

func TestHubRedactsDownstreamAndHistoryAndPreservesErrors(t *testing.T) {
	var output bytes.Buffer
	hub := New(slog.NewJSONHandler(&output, nil), 100)
	logger := slog.New(hub).With("imsi", "234159611634973")
	logger.Warn(
		"delivery to +447700900123 failed",
		"iccid", "8944101234567890123",
		"peer", "+447700900456",
		"error", errors.New("modem rejected MSISDN=447700900789 with +CMS ERROR: 305"),
	)

	entry := hub.History(1, slog.LevelDebug, "")[0]
	if strings.Contains(entry.Message, "447700900123") {
		t.Fatalf("message was not redacted: %q", entry.Message)
	}
	for _, key := range []string{"imsi", "iccid", "peer"} {
		if value := entry.Fields[key]; !strings.Contains(value.(string), "REDACTED") {
			t.Fatalf("%s = %#v, want redacted", key, value)
		}
	}
	errorText, ok := entry.Fields["error"].(string)
	if !ok || !strings.Contains(errorText, "+CMS ERROR: 305") || strings.Contains(errorText, "447700900789") {
		t.Fatalf("error = %#v, want original modem error with identity redacted", entry.Fields["error"])
	}
	if raw := output.String(); strings.Contains(raw, "234159611634973") || strings.Contains(raw, "447700900") {
		t.Fatalf("downstream output leaked an identity: %s", raw)
	}
}

func TestSanitizeEntryProtectsLegacyNestedFields(t *testing.T) {
	entry := SanitizeEntry(Entry{
		Message: "incoming SIP from sip:+447700900123@ims.example",
		Fields: map[string]any{
			"details": map[string]any{"associated_number": "+447700900456", "status": "registered"},
		},
	})
	if strings.Contains(entry.Message, "447700900123") {
		t.Fatalf("message = %q", entry.Message)
	}
	details := entry.Fields["details"].(map[string]any)
	if strings.Contains(details["associated_number"].(string), "447700900456") {
		t.Fatalf("nested field leaked: %#v", details)
	}
}

func TestCardOperationHidesICCIDInOutputHistoryAndLegacyExports(t *testing.T) {
	// Some EC20s expose a hexadecimal nibble inside a physical SIM ID.
	// The operation field is a path, so it has no iccid= label to mask.
	base := "89" + strings.Repeat("0", 13) + "1234"
	for name, id := range map[string]string{
		"internal uppercase": base[:6] + "F" + base[6:],
		"internal lowercase": base[:18] + "f" + base[18:],
		"trailing filler":    base + "F",
		"double filler":      base[:18] + "fF",
		"decimal":            base,
		"long decimal":       strings.Repeat("1", 32),
	} {
		t.Run(name, func(t *testing.T) {
			path := "cards/" + id + "/apns/main"
			want := "cards/" + maskToken(id) + "/apns/main"
			var output bytes.Buffer
			hub := New(slog.NewJSONHandler(&output, nil), 100)
			slog.New(hub).Info("user operation completed", "operation", path)
			if !strings.Contains(output.String(), want) {
				t.Error("downstream log did not redact the complete card path")
			}
			if hub.History(1, slog.LevelInfo, "")[0].Fields["operation"] != want {
				t.Error("log history did not redact the complete card path")
			}
			legacy := SanitizeEntry(Entry{Fields: map[string]any{"operation": path}})
			if legacy.Fields["operation"] != want {
				t.Error("legacy entry did not redact the complete card path")
			}
		})
	}
}

func TestHubSubscription(t *testing.T) {
	hub := New(slog.NewTextHandler(io.Discard, nil), 100)
	entries, cancel := hub.Subscribe(1)
	defer cancel()
	record := slog.NewRecord(time.Now(), slog.LevelError, "failure", 0)
	record.Add("stage", "ims")
	if err := hub.Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	select {
	case entry := <-entries:
		if entry.Level != "error" || entry.Fields["stage"] != "ims" {
			t.Fatalf("entry = %#v", entry)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for log entry")
	}
}

func TestHubClearDropsHistoryAndQueuedEntries(t *testing.T) {
	hub := New(slog.NewTextHandler(io.Discard, nil), 100)
	entries, cancel := hub.Subscribe(4)
	defer cancel()
	logger := slog.New(hub)
	logger.Info("before clear")
	hub.Clear()
	if history := hub.History(10, slog.LevelDebug, ""); len(history) != 0 {
		t.Fatalf("history after Clear = %#v", history)
	}
	select {
	case entry := <-entries:
		t.Fatalf("queued entry survived Clear: %#v", entry)
	default:
	}
	logger.Info("after clear")
	select {
	case entry := <-entries:
		if entry.Message != "after clear" {
			t.Fatalf("entry = %#v", entry)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not remain active after Clear")
	}
}
