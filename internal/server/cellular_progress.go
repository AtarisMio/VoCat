package server

import (
	"log/slog"
	"sync"
	"vocat/internal/modem"
)

// The dial response only acknowledges ATD. Observe the modem's actual call
// state separately. Keep numbers, identifiers and raw AT replies out of logs.
type cellularProgress struct {
	mu   sync.Mutex
	last map[string]string
}

func (p *cellularProgress) observe(log *slog.Logger, deviceID string, response modem.Response) {
	if log == nil {
		return
	}
	calls, err := readCellularVoiceCalls(response)
	if err != nil {
		return
	}
	current := ""
	if len(calls) > 1 {
		current = "multiple"
	}
	if len(calls) == 1 {
		current = [...]string{"active", "held", "dialing", "alerting", "incoming", "waiting"}[calls[0].state]
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last[deviceID] == current {
		return
	}
	if current == "" {
		delete(p.last, deviceID)
		current = "ended"
	} else {
		if p.last == nil {
			p.last = make(map[string]string)
		}
		p.last[deviceID] = current
	}
	log.Info("cellular voice state changed", "event", "call.cellular_state", "category", "call", "device_id", deviceID, "state", current)
}

func (p *cellularProgress) disconnected(log *slog.Logger, deviceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if log != nil && p.last[deviceID] != "" {
		delete(p.last, deviceID)
		log.Warn("cellular call lost its modem", "event", "call.cellular_state", "category", "call", "device_id", deviceID, "state", "device_missing")
	}
}
