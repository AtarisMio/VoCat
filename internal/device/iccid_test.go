package device

import (
	"testing"

	"vocat/internal/modem"
)

func TestEmbeddedFICCIDSnapshot(t *testing.T) {
	for _, test := range []struct{ wire, want string }{
		{`+QCCID: "898600f1234567890123"`, "898600F1234567890123"},
		{"898600F1234567890123", "898600F1234567890123"},
		{"+CCID: 8986001234567890123F", "8986001234567890123"},
		{"+QCCID: 898600F1234567890123F", ""},
		{"+QCCID: 898600F123456789012f", ""},
		{"+QCCID: 898600F123456789012", ""},
		{"+QCCID: 898600F12345678901234", ""},
		{"+QCCID: 898600F123f567890123", ""},
		{"+QCCID: 898600A1234567890123", ""},
		{"+QCCID: 898600F123456789012A", ""},
		{"+QCCID: 888600F1234567890123", ""},
	} {
		response := modem.Response{Lines: []string{test.wire}}
		if got := parseICCIDIdentifier(response, iccidResponsePrefixes, 18, 22); got != test.want {
			t.Errorf("ICCID from %q = %q; want %q", test.wire, got, test.want)
		}
	}
}
