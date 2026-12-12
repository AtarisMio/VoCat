// Package yakpush sends push requests to the YakPhone relay or self-hosted server.
package yakpush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emiago/sipgo/sip"
)

const (
	notifyURL     = "https://push.yakteam.com/v1/notify"
	notifyTimeout = 3 * time.Second
)

type Client struct {
	receiverID, receiverRevision string
	token                        string
	origin                       string
	apiKey                       string
	http                         *http.Client
}

// New configures the managed call relay with the opaque Push Token from YakPhone.
func New(token string) (*Client, error) {
	if !validNonSpaceString(token) {
		return nil, errors.New("YakPhone Push Token is empty or contains invalid characters")
	}
	return &Client{token: token, http: pushHTTPClient()}, nil
}

// NewSelfHosted configures the official YakPhone Push HTTP server. The URL is
// its HTTPS origin or its documented plain HTTP loopback listener.
func NewSelfHosted(baseURL, apiKey string) (*Client, error) {
	if len(apiKey) < 32 || len(apiKey) > 256 || !validNonSpaceString(apiKey) {
		return nil, errors.New("YakPhone self-hosted push requires a valid 32–256 byte API key")
	}
	target, err := url.Parse(baseURL)
	if err != nil || target.Hostname() == "" || target.User != nil || target.ForceQuery ||
		target.RawQuery != "" || target.Fragment != "" || target.RawPath != "" ||
		(target.Path != "" && target.Path != "/") {
		return nil, errors.New("YakPhone self-hosted push requires a server origin without credentials or a path")
	}
	hostName := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
	if hostName == "api.push.apple.com" || hostName == "api.sandbox.push.apple.com" || hostName == "push.yakteam.com" {
		return nil, errors.New("YakPhone self-hosted push expects your installed HTTP service URL")
	}
	host, _ := netip.ParseAddr(hostName)
	if target.Scheme != "https" && !(target.Scheme == "http" && host.IsLoopback() && host.Zone() == "") {
		return nil, errors.New("YakPhone self-hosted push requires HTTPS or a literal loopback address")
	}
	return &Client{origin: target.Scheme + "://" + target.Host, apiKey: apiKey, http: pushHTTPClient()}, nil
}

func pushHTTPClient() *http.Client {
	return &http.Client{
		Timeout: notifyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type notification struct {
	Token string `json:"token"`
	callNotification
	Type string `json:"type"`
}

type callNotification struct {
	CallerURI  string `json:"caller_uri"`
	CallerName string `json:"caller_name"`
	CallID     string `json:"call_id,omitempty"`
}

type messageNotification struct {
	SenderURI  string `json:"sender_uri"`
	SenderName string `json:"sender_name"`
	Body       string `json:"body"`
}

// Notify requests one VoIP wake-up. The handset still connects over SIP.
func (c *Client) Notify(ctx context.Context, callerURI string) error {
	return c.NotifyCall(ctx, callerURI, "")
}

// NotifyCall includes the optional stable PBX identifier for one incoming call.
func (c *Client) NotifyCall(ctx context.Context, callerURI, callID string) error {
	name, err := partyName(callerURI)
	if err != nil {
		return err
	}
	if len(callID) > 256 || !utf8.ValidString(callID) || strings.IndexFunc(callID, unicode.IsControl) >= 0 {
		return errors.New("YakPhone push call ID is invalid")
	}
	call := callNotification{CallerURI: callerURI, CallerName: name, CallID: callID}
	if c.origin != "" {
		return c.post(ctx, c.origin+"/v1/call", call)
	}
	return c.post(ctx, notifyURL, notification{Token: c.token, callNotification: call, Type: "voip"})
}

// SupportsMessage reports whether this client uses the self-hosted message API.
// The server also needs the device's alert_token configured.
func (c *Client) SupportsMessage() bool {
	return c != nil && c.origin != ""
}

// NotifyAlert submits no message, sender or account to the APNs relay.
// Older relays fail closed rather than inserting SMS in the default account.
func (c *Client) NotifyAlert(ctx context.Context) error {
	if !c.SupportsMessage() {
		return errors.New("Yak SMS alerts require the self-hosted relay")
	}
	return c.post(ctx, c.origin+"/v1/alert", struct{}{})
}

// NotifyPreview uses only the relay's display-only endpoint. In particular,
// rejection by an older relay must not create a chat on the default account.
func (c *Client) NotifyPreview(ctx context.Context, title, body string) error {
	if !c.SupportsMessage() {
		return errors.New("Yak SMS previews require the self-hosted relay")
	}
	if len(title) > 256 || !utf8.ValidString(title) || strings.TrimSpace(title) == "" ||
		strings.IndexFunc(title, unicode.IsControl) >= 0 || !utf8.ValidString(body) || strings.TrimSpace(body) == "" {
		return errors.New("invalid Yak SMS preview")
	}
	preview := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}{title, body}

	// Bound the relay request as encoded, including escaped characters. The
	// relay independently fits its smaller APNs envelope. SIP keeps the full text.
	const limit = 16 << 10
	fits := func() bool {
		raw, _ := json.Marshal(preview)
		return len(raw) <= limit
	}
	if len(body) > limit || !fits() {
		end := min(len(body), limit)
		for end < len(body) && !utf8.RuneStart(body[end]) {
			end--
		}
		runes := []rune(body[:end])
		n := sort.Search(len(runes), func(i int) bool {
			preview.Body = string(runes[:i+1]) + "…"
			return !fits()
		})
		preview.Body = string(runes[:n]) + "…"
	}
	return c.post(ctx, c.origin+"/v1/alert", preview)
}

// NotifyMessage delivers a message through the opt-in self-hosted service.
func (c *Client) NotifyMessage(ctx context.Context, senderURI, message string) error {
	if !c.SupportsMessage() {
		return errors.New("YakPhone message delivery requires the self-hosted push service")
	}
	name, err := partyName(senderURI)
	if err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" || len(message) > 4096 || !utf8.ValidString(message) {
		return errors.New("YakPhone push message body is invalid")
	}
	return c.post(ctx, c.origin+"/v1/message", messageNotification{SenderURI: senderURI, SenderName: name, Body: message})
}

func partyName(partyURI string) (string, error) {
	var party sip.Uri
	if len(partyURI) > 1024 || !validNonSpaceString(partyURI) || sip.ParseUri(partyURI, &party) != nil ||
		party.Scheme != "sip" || party.User == "" || len(party.User) > 256 || party.Host == "" || party.Password != "" {
		return "", errors.New("YakPhone push requires a valid SIP URI")
	}
	return party.User, nil
}

func (c *Client) forReceiver(id, revision string) *Client {
	clone := *c
	clone.receiverID, clone.receiverRevision = id, revision
	return &clone
}

func (c *Client) post(ctx context.Context, target string, payload any) error {
	if c.receiverID != "" {
		if !c.SupportsMessage() || (target != c.origin+"/v1/call" && target != c.origin+"/v1/alert") {
			return ErrReceiver
		}
		target = c.origin + "/v2/" + strings.TrimPrefix(target, c.origin+"/v1/")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return errors.New("could not encode YakPhone push request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return errors.New("could not create YakPhone push request")
	}
	req.Header.Set("Content-Type", "application/json")
	if c.receiverID != "" {
		req.Header.Set("X-VoCat-Receiver", c.receiverID)
		req.Header.Set("X-VoCat-Revision", c.receiverRevision)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return context.Canceled
		case errors.Is(err, context.DeadlineExceeded):
			return context.DeadlineExceeded
		default:
			return errors.New("YakPhone push request failed")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("YakPhone push relay returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func validNonSpaceString(value string) bool {
	return value != "" && utf8.ValidString(value) &&
		strings.IndexFunc(value, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) == -1
}
