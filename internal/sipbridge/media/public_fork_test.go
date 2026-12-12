package media

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestForkPublicMediaUsesOneSocketWithSeparateKeys(t *testing.T) {
	addr := freePublicMediaPort(t)
	prepare := func() (*Session, *Session, []byte) {
		t.Helper()
		session, err := PreparePublicSecure(loopback, loopback, advertisedIP, addr.Port())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		phone := secureLoopback(t)
		offer := bytes.ReplaceAll(session.Offer(), []byte(advertisedIP.String()), []byte(loopback.String()))
		answer, err := phone.Answer(offer)
		if err != nil {
			t.Fatal(err)
		}
		return session, phone, answer
	}
	a, other, replyA := prepare()
	b, phone, replyB := prepare()
	if a.conn != nil || b.conn != nil || *a.localKey == *b.localKey {
		t.Fatal("ringing legs allocated a socket or reused SDES keys")
	}
	if err := a.Accept([]byte("invalid")); err == nil || a.conn != nil {
		t.Fatal("bad answer reserved the public port")
	}
	if err := b.Accept(replyB); err != nil {
		t.Fatal(err)
	}
	if err := a.Accept(replyA); err == nil {
		t.Fatal("second leg stole the public socket")
	}
	frame := make([]int16, packetSamples)
	for i := range frame {
		frame[i] = 1000
	}
	if err := other.WritePCM(frame); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]*Session{{phone, b}, {b, phone}} {
		if err := pair[0].WritePCM(frame); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		samples, err := pair[1].ReadPCM(ctx)
		cancel()
		if err != nil || len(samples) != packetSamples || samples[0] != 1008 {
			t.Fatal("winner cannot exchange secure audio", err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenPublicSecure(loopback, loopback, advertisedIP, addr.Port())
	if err != nil {
		t.Fatal("public port leaked", err)
	}
	_ = reopened.Close()
}
