package g711

import "testing"

func TestG711ReferenceSamples(t *testing.T) {
	vectors := []struct {
		sample   int16
		alaw     byte
		alawPCM  int16
		mulaw    byte
		mulawPCM int16
	}{
		{-32768, 0x2a, -32256, 0x00, -32124},
		{-1000, 0x7a, -1008, 0x4e, -988},
		{0, 0xd5, 8, 0xff, 0},
		{1000, 0xfa, 1008, 0xce, 988},
		{32767, 0xaa, 32256, 0x80, 32124},
	}
	for _, vector := range vectors {
		if got := EncodeALaw(vector.sample); got != vector.alaw {
			t.Errorf("A-law encode(%d) = %#02x, want %#02x", vector.sample, got, vector.alaw)
		}
		if got := DecodeALaw(vector.alaw); got != vector.alawPCM {
			t.Errorf("A-law decode(%#02x) = %d, want %d", vector.alaw, got, vector.alawPCM)
		}
		if got := EncodeMuLaw(vector.sample); got != vector.mulaw {
			t.Errorf("mu-law encode(%d) = %#02x, want %#02x", vector.sample, got, vector.mulaw)
		}
		if got := DecodeMuLaw(vector.mulaw); got != vector.mulawPCM {
			t.Errorf("mu-law decode(%#02x) = %d, want %d", vector.mulaw, got, vector.mulawPCM)
		}
	}
}
