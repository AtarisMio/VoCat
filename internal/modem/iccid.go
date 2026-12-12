package modem

import "strings"

// EmbeddedFICCID recognizes a physical SIM identifier reported by some EC20s.
// Keep the internal nibble in the key so it cannot collide with a shorter
// decimal ICCID. Call before stripping any trailing BCD padding. This format
// is for identifying physical cards only, never for encoding eSIM commands.
func EmbeddedFICCID(raw string) string {
	if len(raw) != 20 || !strings.HasPrefix(raw, "89") {
		return ""
	}
	found := false
	for i := 2; i < len(raw); i++ {
		switch c := raw[i]; {
		case c >= '0' && c <= '9':
		case (c == 'F' || c == 'f') && !found && i < len(raw)-1:
			found = true
		default:
			return ""
		}
	}
	if !found {
		return ""
	}
	return strings.ToUpper(raw)
}
