package yakpush

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

func validKey(expected, provided string) bool {
	return len(expected) == 43 && subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

// This handler is deliberately separate from the management router, logs,
// redirects and session cookies. Terminate TLS on a dedicated reverse proxy.
func (s *Settings) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	reject := func() { w.WriteHeader(http.StatusNotFound) }
	if s.origin == "" || r.Method != "POST" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.EscapedPath() != r.URL.Path || !strings.HasPrefix(r.URL.Path, "/yak/token/") {
		reject()
		return
	}
	id, key, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/yak/token/"), "/")
	if !ok || len(key) != 43 || (id != "primary" && len(id) != 32) || strings.Contains(key, "/") {
		reject()
		return
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" || r.Header.Get("Content-Encoding") != "" || len(r.Header.Values("Content-Type")) != 1 {
		reject()
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	if err != nil {
		reject()
		return
	}
	token, ok := callbackToken(body)
	if !ok || !s.updateReport(id, key, token) {
		reject()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

// Accept only the documented one-field YakPhone request. A rotation URL
// grants no access to SMS tokens, keys, subscriptions, exports or SIP.
func callbackToken(raw []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	for _, want := range []any{json.Delim('{'), "voip_token"} {
		if v, err := dec.Token(); err != nil || v != want {
			return "", false
		}
	}
	var value string
	if dec.Decode(&value) != nil || len(value) < 32 || len(value) > 512 || !validDeviceToken(value) {
		return "", false
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false
	}
	return strings.ToLower(value), true
}

// ServeCallback permits only a loopback backend. LAN and WAN use the same
// verified public HTTPS URL, never an unencrypted LAN callback.
func (s *Settings) ServeCallback(ctx context.Context, addr string) error {
	if addr == "" && (s == nil || s.origin == "") {
		return nil
	}
	bind, err := netip.ParseAddrPort(addr)
	if s == nil || s.origin == "" || err != nil || !bind.Addr().IsLoopback() || bind.Port() == 0 {
		return errors.New("Yak callback requires an HTTPS origin and loopback listener")
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: http.HandlerFunc(s.callback), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 4096, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go func() { _ = srv.Serve(listener) }()
	return nil
}
