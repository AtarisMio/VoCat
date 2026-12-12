package endpoint

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

var (
	// ErrMessageOffline indicates no write was attempted. A later registration
	// may make this account reachable.
	ErrMessageOffline = errors.New("no unambiguous registered TLS message route")
	// ErrMessageUnconfirmed means the handset may already have received the
	// message. Never retry the body on another route.
	ErrMessageUnconfirmed = errors.New("SIP message delivery unconfirmed")

	messageSenderPattern = regexp.MustCompile(`^[A-Za-z0-9+._~-]{1,64}$`)
)

// MessageDeferred means the handset explicitly declined this attempt before
// accepting the message. Honor its Retry-After when present.
type MessageDeferred struct{ Delay time.Duration }

func (e *MessageDeferred) Error() string { return "handset temporarily declined SIP message" }

func deferMessage(res *sip.Response) error {
	delay := 30 * time.Second
	if header := res.GetHeader("Retry-After"); header != nil {
		text, _, _ := strings.Cut(strings.TrimSpace(header.Value()), ";")
		if seconds, err := strconv.ParseUint(strings.TrimSpace(text), 10, 32); err == nil && seconds > 0 {
			delay = time.Duration(seconds) * time.Second
		}
	}
	return &MessageDeferred{Delay: delay}
}

// SendMessage sends one out-of-dialog text message on the account's registered
// TLS connection. Only ErrMessageOffline or an explicit MessageDeferred should retry.
func (e *Endpoint) SendMessage(ctx context.Context, binding Binding, sender, body string) error {
	if !messageSenderPattern.MatchString(sender) || body == "" || !utf8.ValidString(body) {
		return errors.New("invalid SIP message sender or body")
	}
	if !e.Secure() {
		return errors.New("SIP messages require TLS")
	}
	if ctx.Err() != nil || !e.messageCurrent(binding) {
		return ErrMessageOffline
	}

	req := sip.NewRequest(sip.MESSAGE, e.remoteURI(binding.peer, binding.user, binding.sipTLS))
	e.addressRequest(req, binding.peer)
	from := &sip.FromHeader{Address: e.localURI(sender)}
	from.Params.Add("tag", sip.GenerateTagN(24))
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: e.localURI(binding.extension)})
	contentType := sip.ContentTypeHeader("text/plain; charset=utf-8")
	req.AppendHeader(&contentType)
	req.SetBody([]byte(body))
	if err := sipgo.ClientRequestBuild(e.client, req); err != nil {
		return errors.New("cannot build SIP message")
	}

	// TransactionRequest would write immediately. Verify the selected socket
	// before Init in case a reconnect reused the same observed IP and port.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := e.client.TransactionLayer().NewClientTransaction(ctx, req)
	if err != nil {
		return ErrMessageOffline
	}
	defer tx.Terminate()
	if connectionTLSFlow(tx.Connection()) != binding.flow || !e.messageCurrent(binding) || ctx.Err() != nil {
		return ErrMessageOffline
	}
	if err := tx.Init(); err != nil {
		// A write error may follow a partial write. Do not expose the request
		// URI in the transport error or assume the message was not received.
		return ErrMessageUnconfirmed
	}
	for {
		select {
		case <-ctx.Done():
			return ErrMessageUnconfirmed
		case <-e.ctx.Done():
			return ErrMessageUnconfirmed
		case <-tx.Done():
			return ErrMessageUnconfirmed
		case res := <-tx.Responses():
			if res == nil || res.Source() != binding.peer.String() || res.IsProvisional() {
				continue
			}
			switch res.StatusCode {
			case 480, 486, 503:
				return deferMessage(res)
			}
			if !res.IsSuccess() {
				return fmt.Errorf("handset rejected SIP message (SIP %d)", res.StatusCode)
			}
			return nil
		}
	}
}

// A handset can select an account by Request-URI user before consulting To.
// Reject a substituted Contact user or a collision on the same TLS connection.
func (e *Endpoint) messageCurrent(binding Binding) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	active := e.flowLocked(binding.extension, binding.peer, binding.flow, now)
	if active == nil || active.binding != binding || binding.flow == nil {
		return false
	}
	// An account's Contact must not impersonate another configured SIP
	// identity, even when the other account is currently offline.
	if _, reserved := e.verifiers[binding.user]; reserved && binding.user != binding.extension {
		return false
	}
	contact := active.contact
	if contact == nil || contact.Address.User != binding.user {
		return false
	}
	for ext, regs := range e.bindings {
		if ext == binding.extension {
			continue
		}
		for _, other := range regs {
			if other.binding.flow == binding.flow && now.Before(other.expiry) && strings.EqualFold(other.binding.user, binding.user) {
				return false
			}
		}
	}
	return true
}
