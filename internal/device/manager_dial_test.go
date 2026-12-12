package device

import (
	"context"
	"errors"
	"strings"
	"testing"

	"vocat/internal/modem"
)

func TestCellularDialFailureDoesNotRetainDestination(t *testing.T) {
	const dial = "ATD+12025550171;"
	commandErr := &modem.CommandError{Command: dial, Final: "ERROR"}
	client := &transcriptClient{steps: []clientStep{{command: dial, err: commandErr}}}
	manager, id := newStartedTestManager(t, client)
	err := manager.WithCellularCallAT(t.Context(), id, func(execute func(context.Context, string) (modem.Response, error)) error {
		_, err := execute(t.Context(), dial)
		return err
	})
	if !errors.Is(err, commandErr) {
		t.Fatal("missing failure from ATD")
	}
	entry, err := manager.Get(id)
	if err != nil || entry.LastError == "" || strings.Contains(entry.LastError, "12025550171") {
		t.Fatal("device status must report an error without a phone number")
	}
	client.assertDone(t)
}
