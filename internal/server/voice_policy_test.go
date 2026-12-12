package server

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"vocat/internal/device"
)

func TestVoiceSIMSummaryFollowsCard(t *testing.T) {
	card := &device.Snapshot{SIMReady: true, ICCID: "898600000001F0000001", IMSI: "460001234567890"}
	check := func(blocked, voice bool) {
		t.Helper()
		summary := modemSummary(card, "", "")
		if summary["service_blocked"] != blocked || summary["cellular_voice_only"] != voice || (summary["blocked_reason"] != "") != blocked {
			t.Fatal("incorrect voice policy")
		}
	}
	t.Setenv("VOCAT_VOICE_SIM_SHA256", "")
	check(true, false)
	t.Setenv("VOCAT_VOICE_SIM_SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte("vocat:voice:v1:"+card.ICCID+":"+card.IMSI))))
	check(false, true)
	if !card.SIMReady || card.IMSI != "460001234567890" {
		t.Fatal("identity modified")
	}
	card.ICCID = "898600000001F0000002"
	check(true, false)
	card.IMSI = "232011234567890"
	check(false, false)
}
