package sipbridge

import (
	"context"
	"crypto/rand"
	"errors"
	"net/netip"
	"testing"
	"time"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/media"
)

func TestApplyDeviceAccountKeepsUnrelatedCredentials(t *testing.T) {
	_, b, u := accountsFixture(t)
	v, err := b.Apply(u)
	if err != nil {
		t.Fatal(err)
	}
	old := b.listener.current
	service := b.listener.service
	other := old.AdditionalExtensions[1]
	a := u.AdditionalExtensions[0]
	a.Password = ""
	a.OutboundEnabled = true
	v2, err := b.ApplyDevice(v.Revision, a)
	if err != nil || !v2.AdditionalExtensions[0].OutboundEnabled || b.listener.current.AdditionalExtensions[0].Verifier != old.AdditionalExtensions[0].Verifier {
		t.Fatal("blank password lost", err)
	}
	if _, err = b.ApplyDevice(v.Revision, a); err == nil {
		t.Fatal("accepted stale device update")
	}
	a.Extension = "1004"
	if _, err = b.ApplyDevice(v2.Revision, a); !errors.Is(err, ErrSIPPasswordRequired) {
		t.Fatal("accepted reuse after rename", err)
	}
	a.Password = rand.Text()
	v, err = b.ApplyDevice(v2.Revision, a)
	if err != nil || b.ExtensionForDevice(a.DeviceID) != a.Extension || b.listener.current.AdditionalExtensions[1] != other || b.listener.current.Verifier != old.Verifier {
		t.Fatal("rename changed another account", err)
	}
	if b.listener.service != service {
		t.Fatal("device edits disconnected the shared listener")
	}
	v, err = b.ApplyDevice(v.Revision, ExtensionUpdate{DeviceID: b.deviceID, Extension: old.Extension, Enabled: false})
	if err != nil || v.AccountEnabled || b.HasDevice(b.deviceID) || !b.HasDevice(other.DeviceID) {
		t.Fatal("primary disable affected another account", err)
	}
	v, err = b.ApplyDevice(v.Revision, ExtensionUpdate{DeviceID: a.DeviceID})
	if err != nil || len(v.AdditionalExtensions) != 1 || b.HasDevice(a.DeviceID) || !b.HasDevice(other.DeviceID) {
		t.Fatal("device removal", err)
	}
}

func TestHandsetDialsOnlyEnabledDeviceAfterNegotiation(t *testing.T) {
	_, b, u := accountsFixture(t)
	u.AdditionalExtensions[1].OutboundEnabled = true
	if _, err := b.Apply(u); err != nil {
		t.Fatal(err)
	}
	local := netip.MustParseAddr("127.0.0.1")
	phone, err := media.Open(local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Close()
	call := &testCellularCall{testIMS: &testIMS{state: "active", media: newTestPCM()}, closed: make(chan struct{})}
	dialed := ""
	b.SetCellularDialer(func(ctx context.Context, id, number string, ringing func()) (CellularCall, error) {
		dialed = id + "/" + number
		ringing()
		return call, nil
	})
	status := 0
	done := make(chan struct{})
	hungUp := false
	invite := endpoint.IncomingInvite{Peer: local, Extension: "1002", Number: "55555", SDP: phone.Offer(), Reject: func(code int) { status = code }, Ringing: func() { status = 180 }, Answer: func(answer []byte) (<-chan struct{}, func(), error) {
		if status != 180 {
			t.Fatal("no ringing")
		}
		if err := phone.Accept(answer); err != nil {
			t.Fatal(err)
		}
		status = 200
		close(done)
		return done, func() { hungUp = true }, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*2)
	defer cancel()
	b.onInvite(ctx, invite)
	if status != 403 || dialed != "" {
		t.Fatal("receive-only line dialed")
	}
	invite.Extension = "1003"
	invite.Current = func() bool { return false }
	b.onInvite(ctx, invite)
	if status != 403 || dialed != "" {
		t.Fatal("stale registration was allowed to dial")
	}
	invite.Current = func() bool { return true }
	invite.SDP = nil
	b.onInvite(ctx, invite)
	if status != 488 || dialed != "" {
		t.Fatal("dialed before media validated", status)
	}
	invite.SDP = phone.Offer()
	b.busy = true
	b.onInvite(ctx, invite)
	if status != 486 || dialed != "" {
		t.Fatal("dialed while busy")
	}
	b.busy = false
	b.onInvite(ctx, invite)
	if status != 200 || dialed != "cell-b/55555" || !hungUp || !channelClosed(call.closed) || b.busy || ctx.Err() != nil {
		t.Fatalf("dial was not routed and released: %d %q", status, dialed)
	}
}
