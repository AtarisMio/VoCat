package endpoint

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

const (
	realm         = "VoCat"
	nonceLifetime = 10 * time.Minute
	nonceLimit    = 128
)

type nonce struct {
	peer   netip.AddrPort
	issued time.Time
	count  int
}

func digestVerifier(cfg Config) (string, error) {
	switch {
	case cfg.DigestHA1 != "" && cfg.Password != "":
		return "", errors.New("SIP requires one credential: a password or a Digest HA1")
	case cfg.DigestHA1 != "":
		decoded, err := hex.DecodeString(cfg.DigestHA1)
		if err != nil || len(decoded) != md5.Size {
			return "", errors.New("SIP Digest HA1 must contain 32 hexadecimal digits")
		}
		return hex.EncodeToString(decoded), nil
	case cfg.Password != "":
		// The registrar advertises SIP Digest MD5 for handset compatibility.
		ha1 := md5.Sum([]byte(cfg.Extension + ":" + realm + ":" + cfg.Password))
		return hex.EncodeToString(ha1[:]), nil
	default:
		return "", errors.New("SIP requires a password or a Digest HA1")
	}
}

func (e *Endpoint) register(req *sip.Request, tx sip.ServerTransaction) {
	peer, allowed := e.allowedSource(req)
	flow := registrationTLSFlow(tx)
	if !allowed || (e.Secure() && flow == nil) {
		e.respond(req, tx, 403, "Forbidden")
		return
	}
	if req.To() == nil || req.From() == nil || req.CallID() == nil || req.CSeq() == nil ||
		req.CSeq().MethodName != sip.REGISTER {
		e.respond(req, tx, 400, "Bad Request")
		return
	}
	if req.To().Address.User != e.extension || req.From().Address.User != e.extension {
		e.respond(req, tx, 403, "Forbidden")
		return
	}

	contact := req.Contact()
	interval, err := expires(req, contact)
	if err != nil || len(req.GetHeaders("Contact")) > 1 ||
		(contact != nil && contact.Address.Wildcard && interval != 0) ||
		!validContactScheme(contact, e.Secure()) {
		e.respond(req, tx, 400, "Bad Request")
		return
	}

	now := time.Now()
	response := e.response(req, 200, "OK")
	e.mu.Lock()
	authenticated, stale := e.authenticateLocked(req, peer, now)
	if !authenticated {
		challenge := e.challengeLocked(peer, now)
		challenge.Stale = stale
		e.mu.Unlock()
		res := e.response(req, 401, "Unauthorized")
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", challenge.String()))
		e.send(tx, res)
		return
	}

	active := e.registrationLocked(now)
	callID, sequence := req.CallID().Value(), req.CSeq().SeqNo
	if contact != nil && active != nil && active.callID == callID && active.cseq >= sequence {
		e.mu.Unlock()
		e.respond(req, tx, 500, "CSeq Out of Order")
		return
	}
	switch {
	case contact == nil:
		// Return current contact without changing a registration query.
	case interval == 0:
		if active != nil && active.binding.peer == peer && active.binding.flow == flow {
			active, e.binding = nil, nil
		}
	default:
		active = &registration{
			binding: Binding{IP: peer.Addr(), peer: peer, user: contactUser(contact, e.extension), flow: flow},
			contact: contact.Clone(),
			expiry:  now.Add(time.Duration(interval) * time.Second), callID: callID, cseq: sequence,
		}
		if flow != nil {
			flow.registered.Store(true)
		}
		e.binding = active
	}
	if active != nil {
		header := active.contact.Clone()
		left := (active.expiry.Sub(now) + time.Second - 1) / time.Second
		header.Params.Add("expires", strconv.FormatInt(int64(left), 10))
		response.AppendHeader(header)
	}
	e.mu.Unlock()
	e.send(tx, response)
}

func validContactScheme(contact *sip.ContactHeader, secure bool) bool {
	return contact == nil || contact.Address.Wildcard || strings.EqualFold(contact.Address.Scheme, "sip") ||
		secure && strings.EqualFold(contact.Address.Scheme, "sips")
}

func (e *Endpoint) authenticateLocked(req *sip.Request, peer netip.AddrPort, now time.Time) (authorized, stale bool) {
	header := req.GetHeader("Authorization")
	if header == nil {
		return false, false
	}
	cred, err := digest.ParseCredentials(header.Value())
	if err != nil || cred.Username != e.extension || cred.Realm != realm ||
		cred.URI != req.Recipient.String() || cred.QOP != "auth" || cred.Cnonce == "" ||
		(cred.Algorithm != "" && !strings.EqualFold(cred.Algorithm, "MD5")) {
		return false, false
	}
	issued, ok := e.auth[cred.Nonce]
	if !ok || now.Sub(issued.issued) >= nonceLifetime {
		return false, true
	}
	if peer != issued.peer || cred.Nc <= issued.count {
		return false, false
	}
	expected, err := digest.Digest(newChallenge(cred.Nonce), digest.Options{
		Method:   string(sip.REGISTER),
		URI:      cred.URI,
		Username: e.extension,
		A1:       e.ha1,
		Cnonce:   cred.Cnonce,
		Count:    cred.Nc,
	})
	if err != nil || subtle.ConstantTimeCompare([]byte(expected.Response), []byte(cred.Response)) != 1 {
		return false, false
	}
	issued.count = cred.Nc
	e.auth[cred.Nonce] = issued
	return true, false
}

func (e *Endpoint) challengeLocked(peer netip.AddrPort, now time.Time) *digest.Challenge {
	var oldestKey string
	var oldest time.Time
	for key, issued := range e.auth {
		if now.Sub(issued.issued) >= nonceLifetime {
			delete(e.auth, key)
			continue
		}
		if oldest.IsZero() || issued.issued.Before(oldest) {
			oldest, oldestKey = issued.issued, key
		}
	}
	if len(e.auth) >= nonceLimit {
		delete(e.auth, oldestKey)
	}
	var random [24]byte
	rand.Read(random[:])
	key := hex.EncodeToString(random[:])
	e.auth[key] = nonce{peer: peer, issued: now}
	return newChallenge(key)
}

func newChallenge(nonce string) *digest.Challenge {
	return &digest.Challenge{Realm: realm, Nonce: nonce, Algorithm: "MD5", QOP: []string{"auth"}}
}
