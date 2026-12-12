package device

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"unicode"

	"vocat/internal/i18n"
)

// BlockedMCCs is the default service policy. A deployment can separately
// select an individual SIM for cellular voice and incoming SMS only.
var BlockedMCCs = map[string]string{
	"460": "中国",
	"461": "中国",
}

// CardMCCMNC splits an IMSI into its mobile country code and mobile network
// code. The MCC is the leading three digits and the MNC the following two or
// three. Empty strings are returned for an unusable IMSI.
func CardMCCMNC(imsi string) (mcc string, mnc string) {
	return CardMCCMNCWithLength(imsi, 0)
}

// CardMCCMNCWithLength uses the MNC length advertised by EF_AD when available.
// Without it the historical three-digit behavior is retained for callers that
// have only an IMSI.
func CardMCCMNCWithLength(imsi string, mncLength int) (mcc string, mnc string) {
	digits := strings.TrimSpace(imsi)
	if len(digits) < 5 ||
		strings.IndexFunc(digits, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
		return "", ""
	}
	if IsPlaceholderIMSI(digits) {
		return "", ""
	}
	mcc = digits[:3]
	mnc = digits[3:]
	if mncLength != 2 && mncLength != 3 {
		mncLength = 3
	}
	if len(mnc) > mncLength {
		mnc = mnc[:mncLength]
	}
	return mcc, mnc
}

// IsPlaceholderIMSI recognizes an unprovisioned/test identity structurally,
// without tying the decision to a vendor-specific hard-coded ICCID. A valid
// subscriber identity cannot consist of an MCC followed only by zeroes; white
// cards commonly ship in exactly that state before a real profile is enabled.
func IsPlaceholderIMSI(imsi string) bool {
	digits := strings.TrimSpace(imsi)
	if len(digits) < 10 || strings.IndexFunc(digits, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
		return false
	}
	return strings.Trim(digits[3:], "0") == ""
}

// RegionBlockReason returns a human-readable reason when the SIM identified by
// the IMSI belongs to a blocked region. It returns an empty string when the
// card is allowed or when the IMSI is unavailable: only a confirmed blocked
// MCC triggers a block (fail-open), so a transient IMSI read failure never
// denies service to a legitimate card.
func RegionBlockReason(imsi string) string {
	mcc, _ := CardMCCMNC(imsi)
	country, blocked := BlockedMCCs[mcc]
	if !blocked {
		return ""
	}
	return i18n.Tf("SIM 卡归属地为%s（MCC %s），本服务不向该地区卡片提供数据/短信/VoWiFi", i18n.T(country), mcc)
}

// CellularRadioPolicy applies only to registration for cellular calls and
// receiving messages. Outbound SMS, data and VoWiFi use RegionBlockReason
// directly. A USB path, display name or IMEI alone never grants a SIM access.
func CellularRadioPolicy(s *Snapshot) (blockedReason string, voiceOnly bool) {
	if s == nil {
		return "", false
	}
	imsi := strings.TrimSpace(s.IMSI)
	reason := RegionBlockReason(imsi)
	if reason == "" || !s.SIMReady {
		return reason, false
	}
	iccid := strings.ToUpper(strings.TrimSpace(s.ICCID))
	if len(iccid) < 18 || len(iccid) > 22 || len(imsi) != 15 ||
		strings.Trim(imsi, "0123456789") != "" || strings.Trim(iccid, "0123456789F") != "" {
		return reason, false
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("vocat:voice:v1:"+iccid+":"+imsi)))
	for _, item := range strings.Split(os.Getenv("VOCAT_VOICE_SIM_SHA256"), ",") {
		if strings.EqualFold(strings.TrimSpace(item), digest) {
			return "", true
		}
	}
	return reason, false
}

// regionBlockError reports whether the currently inserted SIM must not be
// served. It reads only the cached snapshot IMSI and never issues an extra AT
// command. A missing snapshot or IMSI yields nil (fail-open).
func (manager *Manager) regionBlockError(state *managedDevice) error {
	manager.mu.RLock()
	var snapshot *Snapshot
	if state.snapshot != nil {
		value := *state.snapshot
		snapshot = &value
	}
	manager.mu.RUnlock()
	if snapshot == nil {
		return nil
	}
	if reason := RegionBlockReason(snapshot.IMSI); reason != "" {
		return fmt.Errorf("%w: %s", ErrRegionBlocked, reason)
	}
	return nil
}
