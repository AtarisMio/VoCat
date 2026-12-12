package endpoint

import (
	"context"
	"errors"
	"mime"
	"slices"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// incomingDialog is present only when the registered phone originated a call.
type incomingDialog struct {
	sequence uint32
	ack      chan struct{}
	cancel   context.CancelFunc
}

// A registered connection may carry more than one account. Never infer the
// caller from the socket or Contact alone. Require a fresh INVITE Digest for
// the exact From identity, method and destination, even over mutual TLS.
func (e *Endpoint) receiveInvite(req *sip.Request, tx sip.ServerTransaction) {
	peer, allowed := e.allowedSource(req)
	if e.onInvite == nil || !allowed {
		e.respond(req, tx, 403, "Forbidden")
		return
	}
	if req.From() == nil || req.To() == nil || req.CallID() == nil || req.CallID().Value() == "" || req.CSeq() == nil || req.CSeq().MethodName != sip.INVITE ||
		req.To().Params.Has("tag") || req.From().Params.GetOr("tag", "") == "" || req.Contact() == nil || req.Contact().Address.Wildcard ||
		!validContactScheme(req.Contact(), e.Secure()) || len(req.GetHeaders("Contact")) != 1 ||
		req.Recipient.Password != "" || !(strings.EqualFold(req.Recipient.Scheme, "sip") || e.Secure() && strings.EqualFold(req.Recipient.Scheme, "sips")) ||
		!callerPattern.MatchString(req.Recipient.User) || req.To().Address.User != req.Recipient.User {
		e.respond(req, tx, 400, "Bad Request")
		return
	}
	extension := req.From().Address.User
	now := time.Now()
	e.mu.Lock()
	active := e.registrationLocked(extension, now)
	if active == nil || active.binding.peer != peer || active.binding.flow != registrationTLSFlow(tx) {
		e.mu.Unlock()
		e.respond(req, tx, 403, "Forbidden")
		return
	}
	binding := active.binding
	authenticated, stale := e.authenticateLocked(req, peer, extension, now)
	if !authenticated {
		challenge := e.challengeLocked(peer, extension, req.Method, now)
		challenge.Stale = stale
		e.mu.Unlock()
		res := e.response(req, 401, "Unauthorized")
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", challenge.String()))
		e.send(tx, res)
		return
	}
	e.mu.Unlock()
	contentType := ""
	if h := req.GetHeader("Content-Type"); h != nil {
		contentType, _, _ = mime.ParseMediaType(h.Value())
	}
	var rejection string
	switch {
	case len(req.Body()) == 0:
		rejection = "sdp_missing"
	case len(req.Body()) > 65535:
		rejection = "sdp_oversize"
	case contentType != "application/sdp":
		rejection = "sdp_content_type"
	}
	if rejection != "" {
		if e.logger != nil {
			e.logger.Warn("SIP offer rejected", "status", 488, "reason", rejection)
		}
		e.respond(req, tx, 488, "Not Acceptable Here")
		return
	}

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	if !tx.OnCancel(func(*sip.Request) { cancel() }) || ctx.Err() != nil {
		return
	}
	if err := tx.Respond(e.response(req, 100, "Trying")); err != nil {
		return
	}
	go e.watchHandset(ctx, cancel, binding)

	// All early/final replies for this INVITE use the same To tag.
	tag := sip.GenerateTagN(24)
	reply := func(code int, reason string) *sip.Response {
		res := e.response(req, code, reason)
		res.To().Params.Add("tag", tag)
		if code < 300 {
			contact := &sip.ContactHeader{Address: e.localURI(extension)}
			contact.Address.Port = int(e.address.Port())
			if e.Secure() {
				contact.Address.Scheme = "sips"
			}
			res.AppendHeader(contact)
		}
		return res
	}
	// Callbacks are owned by the bridge handler. Only that handler may send
	// provisional/final replies. A matched CANCEL is answered by sipgo.
	finished := false
	reject := func(code int) {
		if finished || tx.Err() != nil || e.ctx.Err() != nil {
			return
		}
		if ctx.Err() != nil {
			// The registration ended while the INVITE was pending. A matched
			// CANCEL already has a final response and a transaction error.
			code = 480
		}
		finished = true
		reason := map[int]string{
			400: "Bad Request", 403: "Forbidden", 404: "Not Found", 408: "Request Timeout",
			480: "Temporarily Unavailable", 486: "Busy Here", 488: "Not Acceptable Here",
			500: "Server Internal Error", 502: "Bad Gateway", 503: "Service Unavailable",
			504: "Server Time-out", 603: "Decline",
		}[code]
		if reason == "" {
			code, reason = 500, "Server Internal Error"
		}
		e.send(tx, reply(code, reason))
	}
	defer reject(500)
	var dialog *Dialog
	defer func() {
		if dialog != nil {
			dialog.finish()
		}
	}()
	e.onInvite(ctx, IncomingInvite{
		Extension: extension, Number: req.Recipient.User, Peer: binding.IP, SDP: slices.Clone(req.Body()),
		Current: func() bool { return e.current(binding) },
		Reject:  reject,
		Ringing: func() {
			if !finished && ctx.Err() == nil {
				if err := tx.Respond(reply(180, "Ringing")); err != nil {
					cancel()
				}
			}
		},
		Answer: func(sdp []byte) (<-chan struct{}, func(), error) {
			if finished || ctx.Err() != nil || len(sdp) == 0 {
				return nil, nil, errors.New("SIP call is not answerable")
			}
			if !e.current(binding) {
				reject(480)
				return nil, nil, errors.New("SIP registration changed")
			}
			finished = true
			res := reply(200, "OK")
			ct := sip.ContentTypeHeader("application/sdp")
			res.AppendHeader(&ct)
			res.SetBody(slices.Clone(sdp))
			var err error
			dialog, err = e.answerHandset(ctx, cancel, req, tx, res, binding)
			if err != nil {
				return nil, nil, err
			}
			return dialog.Done(), func() { _ = dialog.Hangup(e.ctx) }, nil
		},
	})
}

func (e *Endpoint) watchHandset(ctx context.Context, cancel context.CancelFunc, binding Binding) {
	defer cancel()
	var closed <-chan struct{}
	if binding.flow != nil {
		closed = binding.flow.done
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closed:
			return
		case <-ticker.C:
			if !e.current(binding) {
				return
			}
		}
	}
}

func (e *Endpoint) answerHandset(ctx context.Context, cancel context.CancelFunc, req *sip.Request, tx sip.ServerTransaction, res *sip.Response, binding Binding) (*Dialog, error) {
	id, err := sip.DialogIDFromResponse(res)
	if err != nil {
		return nil, err
	}
	from, to := res.To().AsFrom(), req.From().AsTo()
	bye := sip.NewRequest(sip.BYE, e.remoteURI(binding.peer, contactUser(req.Contact(), binding.user)))
	e.addressRequest(bye, binding.peer)
	bye.AppendHeader(&from)
	bye.AppendHeader(&to)
	bye.AppendHeader(sip.HeaderClone(req.CallID()))
	bye.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: sip.BYE})
	dialog := &Dialog{endpoint: e, binding: binding, id: id, bye: bye, done: make(chan struct{}),
		incoming: &incomingDialog{sequence: req.CSeq().SeqNo, ack: make(chan struct{}, 1), cancel: cancel}}
	e.mu.Lock()
	e.dialogs[id] = dialog
	e.mu.Unlock()
	stop := context.AfterFunc(ctx, dialog.finish)
	defer func() {
		if err != nil {
			stop()
			dialog.finish()
		}
	}()
	// Keep 2xx retransmissions independent of the transaction lifetime and
	// stop as soon as we have a matching ACK (including a new Via branch).
	delay := sip.T1
	timeout := time.NewTimer(64 * sip.T1)
	defer timeout.Stop()
	resend := time.NewTimer(delay)
	defer resend.Stop()
	if err = tx.Respond(res); err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-timeout.C:
			err = errors.New("SIP answer not acknowledged")
		case <-resend.C:
			err = tx.Respond(res)
			delay = min(delay*2, sip.T2)
			resend.Reset(delay)
		case <-dialog.incoming.ack:
			return dialog, nil
		case ack := <-tx.Acks():
			if ack != nil {
				e.receiveAck(ack, tx)
			}
		}
		if err != nil {
			return nil, err
		}
	}
}

func (e *Endpoint) handsetDialog(req *sip.Request, tx sip.ServerTransaction) *Dialog {
	id, err := sip.DialogIDFromRequestUAS(req)
	if err != nil {
		return nil
	}
	peer, ok := e.allowedSource(req)
	if !ok {
		return nil
	}
	e.mu.Lock()
	d := e.dialogs[id]
	e.mu.Unlock()
	if d == nil || d.incoming == nil || d.binding.peer != peer || d.binding.flow != registrationTLSFlow(tx) || req.From().Address.User != d.binding.extension {
		return nil
	}
	return d
}

func (e *Endpoint) receiveAck(req *sip.Request, tx sip.ServerTransaction) {
	if req.CSeq() == nil || req.CSeq().MethodName != sip.ACK {
		return
	}
	if d := e.handsetDialog(req, tx); d != nil && req.CSeq().SeqNo == d.incoming.sequence {
		select {
		case d.incoming.ack <- struct{}{}:
		default:
		}
	}
}
