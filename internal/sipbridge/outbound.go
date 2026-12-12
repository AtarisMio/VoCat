package sipbridge

import (
	"context"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/media"
)

// The dialer returns an answered cellular call and retains the device reservation
// until Close. It must release any partially established call on cancellation.
type CellularDialer func(ctx context.Context, deviceID, number string, ringing func()) (CellularCall, error)

func (b *Bridge) SetCellularDialer(dial CellularDialer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dialCellular = dial
}

// onInvite is invoked only after endpoint authentication and flow verification.
// Snapshot the route while reserving the listener, before opening any modem.
func (b *Bridge) onInvite(ctx context.Context, call endpoint.IncomingInvite) {
	b.mu.Lock()
	route, ok := b.routeLocked(call.Extension)
	if !ok || !route.OutboundEnabled || b.dialCellular == nil || !b.listener.running() || ctx.Err() != nil || call.Current == nil || !call.Current() {
		b.mu.Unlock()
		call.Reject(403)
		return
	}
	if b.busy || b.test != nil || len(b.claims) > 0 {
		b.mu.Unlock()
		call.Reject(486)
		return
	}
	b.busy = true
	dial := b.dialCellular
	mediaPath := b.listener.mediaRoute()
	b.mu.Unlock()
	defer func() { b.mu.Lock(); b.busy = false; b.mu.Unlock() }()

	session, err := mediaPath.open(call.Peer)
	if err != nil {
		call.Reject(500)
		return
	}
	defer session.Close()
	answer, err := session.Answer(call.SDP)
	if err != nil {
		// SDP can contain SRTP keys. Only log a fixed rejection category.
		if b.logger != nil {
			b.logger.Warn("SIP offer rejected", "status", 488, "reason", media.OfferRejection(err))
		}
		call.Reject(488)
		return
	}
	if ctx.Err() != nil || !call.Current() {
		call.Reject(480)
		return
	}
	carrier, err := dial(ctx, route.DeviceID, call.Number, call.Ringing)
	if err != nil || carrier == nil {
		call.Reject(480)
		return
	}
	defer carrier.Close()
	defer hangupAnsweredCarrier(carrier)
	audioCtx, stopAudio := watchCall(ctx, carrier, "active", 0)
	defer stopAudio()
	mediaCtx, stopMedia := context.WithTimeout(audioCtx, mediaTimeout)
	stream, err := carrier.CallMedia(mediaCtx)
	stopMedia()
	if err != nil || audioCtx.Err() != nil {
		call.Reject(480)
		return
	}
	done, hangup, err := call.Answer(answer)
	if err != nil {
		return
	}
	defer hangup()
	go cancelWhenPhoneEnds(audioCtx, stopAudio, done)
	relayAudio(audioCtx, handsetAudio{session}, stream)
}
