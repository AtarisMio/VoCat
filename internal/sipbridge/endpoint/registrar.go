package endpoint

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

const (
	realm                   = "VoCat"
	nonceLifetime           = 10 * time.Minute
	nonceLimit              = 128
	maxBindingsPerExtension = 16
)

type nonce struct {
	extension string
	method    sip.RequestMethod
	peer      netip.AddrPort
	issued    time.Time
	count     int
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
	extension := req.To().Address.User
	if req.From().Address.User != extension {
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
	if _, exists := e.verifiers[extension]; !exists {
		e.mu.Unlock()
		e.respond(req, tx, 403, "Forbidden")
		return
	}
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

	regs := e.registrationsLocked(extension, now)
	index := slices.IndexFunc(regs, func(reg *registration) bool {
		return reg.binding.peer == peer && reg.binding.flow == flow
	})
	var active *registration
	if index >= 0 {
		active = regs[index]
	}
	callID, sequence := req.CallID().Value(), req.CSeq().SeqNo
	if contact != nil && active != nil && active.callID == callID && active.cseq >= sequence {
		e.mu.Unlock()
		e.respond(req, tx, 500, "CSeq Out of Order")
		return
	}
	switch {
	case contact == nil:
		// Authenticated query. No registration is changed.
	case interval == 0:
		// A phone signing out (including Contact: *) must not log out
		// sibling handsets on the same extension.
		if active != nil {
			regs = slices.Delete(regs, index, index+1)
		}
	default:
		user := contactUser(contact, extension)
		binding := Binding{IP: peer.Addr(), extension: extension, peer: peer, user: user, flow: flow, sipTLS: e.sipOverTLS(req), registeredAt: now}
		fresh := &registration{binding: binding, contact: contact.Clone(), expiry: now.Add(time.Duration(interval) * time.Second), callID: callID, cseq: sequence}
		if active != nil && active.binding.user == user && active.binding.sipTLS == binding.sipTLS {
			fresh.binding = active.binding
			regs[index] = fresh
		} else {
			if active != nil {
				regs = slices.Delete(regs, index, index+1)
			}
			if len(regs) >= maxBindingsPerExtension {
				e.mu.Unlock()
				e.respond(req, tx, 403, "Registration Limit")
				return
			}
			regs = slices.Insert(regs, 0, fresh)
		}
		if flow != nil {
			flow.registered.Store(true)
		}
	}
	if len(regs) == 0 {
		delete(e.bindings, extension)
	} else {
		e.bindings[extension] = regs
	}
	// Keep a normal refresh or sign-out specific to the requesting flow.
	// Explicit queries return all bindings in newest-first order.
	for _, reg := range regs {
		if contact != nil && (reg.binding.peer != peer || reg.binding.flow != flow) {
			continue
		}
		header := reg.contact.Clone()
		left := (reg.expiry.Sub(now) + time.Second - 1) / time.Second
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

func (e *Endpoint) authenticateLocked(req *sip.Request, peer netip.AddrPort, extension string, now time.Time) (authorized, stale bool) {
	header := req.GetHeader("Authorization")
	if header == nil {
		return false, false
	}
	cred, err := digest.ParseCredentials(header.Value())
	if err != nil || cred.Username != extension || cred.Realm != realm ||
		cred.URI != req.Recipient.String() || cred.QOP != "auth" || cred.Cnonce == "" ||
		(cred.Algorithm != "" && !strings.EqualFold(cred.Algorithm, "MD5")) {
		return false, false
	}
	issued, ok := e.auth[cred.Nonce]
	if !ok || now.Sub(issued.issued) >= nonceLifetime {
		return false, true
	}
	if issued.extension != extension || issued.method != req.Method || peer != issued.peer || cred.Nc <= issued.count {
		return false, false
	}
	expected, err := digest.Digest(newChallenge(cred.Nonce), digest.Options{
		Method:   string(req.Method),
		URI:      cred.URI,
		Username: extension,
		A1:       e.verifiers[extension],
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

func (e *Endpoint) challengeLocked(peer netip.AddrPort, extension string, method sip.RequestMethod, now time.Time) *digest.Challenge {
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
	e.auth[key] = nonce{peer: peer, extension: extension, method: method, issued: now}
	return newChallenge(key)
}

func newChallenge(nonce string) *digest.Challenge {
	return &digest.Challenge{Realm: realm, Nonce: nonce, Algorithm: "MD5", QOP: []string{"auth"}}
}
