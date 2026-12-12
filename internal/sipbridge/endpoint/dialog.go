package endpoint

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

const (
	dialTimeout   = 45 * time.Second
	hangupTimeout = 4 * time.Second

	// TestCaller is the reserved, non-routable identity for a local audio test.
	TestCaller = "vocat-test"
)

// Dialog is the accepted call with its handset SDP answer.
type Dialog struct {
	SDP []byte

	endpoint *Endpoint
	binding  Binding
	id       string
	bye      *sip.Request
	done     chan struct{}
	close    sync.Once
	end      sync.Once
	endErr   error
	incoming *incomingDialog
}

// Done closes when the handset or the bridge ends the dialog.
func (d *Dialog) Done() <-chan struct{} {
	return d.done
}

func (d *Dialog) finish() {
	d.close.Do(func() {
		d.endpoint.mu.Lock()
		if d.endpoint.dialogs[d.id] == d {
			delete(d.endpoint.dialogs, d.id)
		}
		d.endpoint.mu.Unlock()
		close(d.done)
		if d.incoming != nil {
			d.incoming.cancel()
		}
	})
}

// Hangup sends a BYE once and releases the dialog even if the handset is gone.
func (d *Dialog) Hangup(ctx context.Context) error {
	d.end.Do(func() {
		defer d.finish()
		select {
		case <-d.done:
			return
		default:
		}
		if !d.endpoint.bindingActive(d.binding) {
			d.endErr = errNoRegisteredTLSFlow
			return
		}
		ctx, cancel := context.WithTimeout(ctx, hangupTimeout)
		defer cancel()
		res, err := d.endpoint.client.Do(ctx, d.bye.Clone())
		switch {
		case err != nil:
			d.endErr = fmt.Errorf("send handset BYE: %w", err)
		case res.Source() != d.binding.peer.String():
			d.endErr = errors.New("handset BYE response has an unexpected source")
		case res.StatusCode != 200 && res.StatusCode != 481:
			d.endErr = fmt.Errorf("handset rejected BYE with SIP %d", res.StatusCode)
		}
	})
	return d.endErr
}

// Dial invites the currently registered handset and waits for a SIP answer.
func (e *Endpoint) Dial(ctx context.Context, binding Binding, caller string, offer []byte) (*Dialog, error) {
	if !e.current(binding) {
		return nil, errors.New("handset registration has changed or expired")
	}
	if len(offer) == 0 {
		return nil, errors.New("handset INVITE requires an SDP offer")
	}
	if caller != TestCaller && !callerPattern.MatchString(caller) {
		caller = "anonymous"
	}

	req := sip.NewRequest(sip.INVITE, e.remoteURI(binding.peer, binding.user, binding.sipTLS))
	e.addressRequest(req, binding.peer)
	from := &sip.FromHeader{Address: e.localURI(caller)}
	from.Params.Add("tag", sip.GenerateTagN(24))
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: e.localURI(binding.extension)})
	req.AppendHeader(e.dialogContact(binding.extension, binding.sipTLS))
	contentType := sip.ContentTypeHeader("application/sdp")
	req.AppendHeader(&contentType)
	req.SetBody(slices.Clone(offer))

	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	// Pin this offer (including its SDES key) to the selected registration.
	// A reconnect at the same address must never receive another flow's INVITE.
	if err := sipgo.ClientRequestBuild(e.client, req); err != nil {
		return nil, errors.New("cannot build handset invite")
	}
	tx, err := e.client.TransactionLayer().NewClientTransaction(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("invite handset: %w", err)
	}
	if (e.Secure() && connectionTLSFlow(tx.Connection()) != binding.flow) || !e.current(binding) || ctx.Err() != nil {
		tx.Terminate()
		return nil, errors.New("handset registration changed or invite canceled")
	}
	if err := tx.Init(); err != nil {
		tx.Terminate()
		return nil, fmt.Errorf("invite handset: %w", err)
	}
	provisional := false
	for {
		select {
		case <-ctx.Done():
			go e.cancelInvite(tx, req, binding, provisional)
			return nil, ctx.Err()
		case <-e.ctx.Done():
			tx.Terminate()
			return nil, e.ctx.Err()
		case <-tx.Done():
			return nil, fmt.Errorf("handset INVITE failed: %w", transactionError(tx))
		case res := <-tx.Responses():
			if res == nil || res.Source() != binding.peer.String() {
				continue
			}
			if res.IsProvisional() {
				provisional = true
				continue
			}
			switch res.StatusCode {
			case 200:
				return e.acceptInvite(tx, req, res, binding)
			case 486, 600, 603:
				return nil, fmt.Errorf("%w (SIP %d)", ErrDeclined, res.StatusCode)
			default:
				return nil, fmt.Errorf("handset returned SIP %d", res.StatusCode)
			}
		}
	}
}

func transactionError(tx sip.ClientTransaction) error {
	if err := tx.Err(); err != nil {
		return err
	}
	return errors.New("transaction ended")
}

func (e *Endpoint) acceptInvite(tx sip.ClientTransaction, invite *sip.Request, res *sip.Response, binding Binding) (*Dialog, error) {
	if !e.bindingActive(binding) {
		return nil, errNoRegisteredTLSFlow
	}
	peer := binding.peer
	id, err := sip.DialogIDFromResponse(res)
	if err != nil {
		return nil, fmt.Errorf("handset INVITE answer: %w", err)
	}
	user := contactUser(res.Contact(), invite.Recipient.User)
	dialog := &Dialog{
		SDP: slices.Clone(res.Body()), endpoint: e, binding: binding, id: id, done: make(chan struct{}),
		bye: e.dialogRequest(sip.BYE, peer, user, invite, res.To(), invite.CSeq().SeqNo+1),
	}
	e.mu.Lock()
	e.dialogs[id] = dialog
	e.mu.Unlock()

	ack := e.dialogRequest(sip.ACK, peer, user, invite, res.To(), invite.CSeq().SeqNo)
	if err := e.client.WriteRequest(ack); err != nil {
		dialog.finish()
		return nil, fmt.Errorf("acknowledge handset INVITE answer: %w", err)
	}
	tx.OnRetransmission(func(duplicate *sip.Response) {
		if duplicate.StatusCode != 200 || duplicate.Source() != peer.String() || !e.bindingActive(binding) {
			return
		}
		if duplicateID, err := sip.DialogIDFromResponse(duplicate); err == nil && duplicateID == id {
			_ = e.client.WriteRequest(ack.Clone())
		}
	})
	var flowClosed <-chan struct{}
	if binding.flow != nil {
		flowClosed = binding.flow.done
	}
	go func() {
		select {
		case <-e.ctx.Done():
			dialog.finish()
		case <-flowClosed:
			dialog.finish()
		case <-dialog.Done():
		}
	}()

	header := res.GetHeader("Content-Type")
	contentType := ""
	if header != nil {
		contentType, _, _ = mime.ParseMediaType(header.Value())
	}
	if contentType != "application/sdp" || len(dialog.SDP) == 0 {
		go func() { _ = dialog.Hangup(e.ctx) }()
		return nil, errors.New("handset INVITE answer is missing SDP")
	}
	return dialog, nil
}

func (e *Endpoint) dialogRequest(method sip.RequestMethod, peer netip.AddrPort, user string, invite *sip.Request, to *sip.ToHeader, sequence uint32) *sip.Request {
	// Always use the registered transport address. A Contact or
	// Record-Route supplied by the handset cannot change where requests are sent.
	req := sip.NewRequest(method, e.remoteURI(peer, user, e.sipOverTLS(invite)))
	e.addressRequest(req, peer)
	req.AppendHeader(sip.HeaderClone(invite.From()))
	req.AppendHeader(sip.HeaderClone(to))
	req.AppendHeader(sip.HeaderClone(invite.CallID()))
	req.AppendHeader(&sip.CSeqHeader{SeqNo: sequence, MethodName: method})
	return req
}

func (e *Endpoint) cancelInvite(inviteTx sip.ClientTransaction, invite *sip.Request, binding Binding, provisional bool) {
	// A UAC waits for a provisional response before sending CANCEL. Keep
	// reading the INVITE after CANCEL to ACK a simultaneous final 2xx and
	// hang up that dialog. The bridge caller can stop waiting immediately.
	ctx, cancel := context.WithTimeout(e.ctx, 64*sip.T1)
	defer cancel()
	final := false
	peer := binding.peer
	defer func() {
		if !final {
			inviteTx.Terminate()
		}
	}()

	var cancelResponses <-chan *sip.Response
	sent := false
	for {
		if provisional && !sent {
			if !e.bindingActive(binding) {
				return
			}
			sent = true
			req := e.dialogRequest(sip.CANCEL, peer, invite.Recipient.User, invite, invite.To(), invite.CSeq().SeqNo)
			req.PrependHeader(sip.HeaderClone(invite.Via()))
			tx, err := e.client.TransactionRequest(ctx, req)
			if err == nil {
				defer tx.Terminate()
				cancelResponses = tx.Responses()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-inviteTx.Done():
			return
		case <-cancelResponses:
			// Drain CANCEL responses while waiting for the INVITE result.
		case res := <-inviteTx.Responses():
			if res == nil || res.Source() != peer.String() {
				continue
			}
			if res.IsProvisional() {
				provisional = true
				continue
			}
			final = true
			if res.StatusCode == 200 {
				if dialog, err := e.acceptInvite(inviteTx, invite, res, binding); err == nil {
					_ = dialog.Hangup(ctx)
				}
			}
			return
		}
	}
}

func (e *Endpoint) receiveBye(req *sip.Request, tx sip.ServerTransaction) {
	peer, allowed := e.allowedSource(req)
	if !allowed {
		e.respond(req, tx, 403, "Forbidden")
		return
	}
	if req.CSeq() == nil || req.CSeq().MethodName != sip.BYE {
		e.respond(req, tx, 400, "Bad Request")
		return
	}
	id, err := sip.DialogIDFromRequestUAC(req)
	if err != nil {
		e.respond(req, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	e.mu.Lock()
	dialog := e.dialogs[id]
	e.mu.Unlock()
	if dialog == nil || dialog.incoming != nil {
		dialog = e.handsetDialog(req, tx)
		if dialog != nil && req.CSeq().SeqNo <= dialog.incoming.sequence {
			dialog = nil
		}
	}
	if dialog == nil || dialog.binding.peer != peer || dialog.binding.flow != registrationTLSFlow(tx) {
		e.respond(req, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	e.respond(req, tx, 200, "OK")
	dialog.finish()
}
