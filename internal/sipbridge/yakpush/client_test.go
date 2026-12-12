package yakpush

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

type testTransport func(*http.Request) (*http.Response, error)

func (run testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return run(req) }

func testClient(t *testing.T) *Client {
	t.Helper()
	client, err := New("example-test_token+opaque==")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestNotifySendsOnlyDocumentedVoIPFields(t *testing.T) {
	client := testClient(t)
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != "https://push.yakteam.com/v1/notify" {
			t.Fatalf("unexpected endpoint: %s %s", req.Method, req.URL)
		}
		if contentType := req.Header.Get("Content-Type"); contentType != "application/json" {
			t.Fatalf("unexpected content type: %s", contentType)
		}
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"token":       "example-test_token+opaque==",
			"caller_uri":  "sip:+4312345@192.168.50.1",
			"caller_name": "+4312345",
			"type":        "voip",
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("unexpected request payload: %v", body)
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	if err := client.Notify(t.Context(), "sip:+4312345@192.168.50.1"); err != nil {
		t.Fatal(err)
	}
}

func TestNotifyNeverFollowsRedirectOrReportsRelayBody(t *testing.T) {
	client := testClient(t)
	var calls int
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://example.invalid/notify"}},
			Body:       io.NopCloser(strings.NewReader("unexpected token or relay data")),
		}, nil
	})
	err := client.Notify(t.Context(), "sip:anonymous@192.168.50.1")
	if calls != 1 || err == nil || err.Error() != "YakPhone push relay returned HTTP 307" {
		t.Fatalf("redirect follow-up or unredacted error: calls=%d, err=%v", calls, err)
	}
}

func TestNotifyHonorsContextAndRedactsTransportError(t *testing.T) {
	client := testClient(t)
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("private request contents")
	})
	if err := client.Notify(t.Context(), "sip:anonymous@192.168.50.1"); err == nil ||
		err.Error() != "YakPhone push request failed" {
		t.Fatalf("unredacted error: %v", err)
	}

	client.http.Timeout = 20 * time.Millisecond
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	if err := client.Notify(t.Context(), "sip:anonymous@192.168.50.1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected bounded timeout, got %v", err)
	}
}

func TestRejectsMalformedInputsWithoutRequest(t *testing.T) {
	for _, bad := range []string{"", "token two", "token\n", "token\x00"} {
		if _, err := New(bad); err == nil {
			t.Errorf("token %q was accepted", bad)
		}
	}

	client := testClient(t)
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("malformed caller URI reached the transport")
		return nil, nil
	})
	for _, bad := range []string{"anonymous", "https://other.invalid", "sip:1001:private-value@192.168.50.1", "sip:news\n@192.168.50.1"} {
		if err := client.Notify(t.Context(), bad); err == nil {
			t.Errorf("invalid caller URI was accepted")
		}
	}
}

const sidecarTestKey = "sidecar-test-api-key-not-used-in-production"

func TestSelfHostedUsesDocumentedCallAndMessageRequests(t *testing.T) {
	client, err := NewSelfHosted("http://127.0.0.1:8787/", sidecarTestKey)
	if err != nil {
		t.Fatal(err)
	}
	if !client.SupportsMessage() {
		t.Fatal("self-hosted client must support messages")
	}

	expected := []struct {
		path string
		body map[string]string
	}{
		{"/v1/call", map[string]string{
			"caller_uri": "sip:+4312345@192.168.50.1", "caller_name": "+4312345", "call_id": "call-sip-id",
		}},
		{"/v1/message", map[string]string{
			"sender_uri": "sip:+4312345@192.168.50.1", "sender_name": "+4312345", "body": "本地测试",
		}},
	}
	var observed int
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		if observed >= len(expected) {
			t.Fatalf("unexpected extra request")
		}
		want := expected[observed]
		observed++
		if req.Method != http.MethodPost || req.URL.String() != "http://127.0.0.1:8787"+want.path {
			t.Fatalf("unexpected sidecar request: %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer "+sidecarTestKey || req.Header.Get("Content-Type") != "application/json" {
			t.Fatal("sidecar request is missing required headers")
		}
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(body, want.body) {
			t.Fatalf("unexpected request payload: %v", body)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	ctx := t.Context()
	uri := "sip:+4312345@192.168.50.1"
	if err := client.NotifyCall(ctx, uri, "call-sip-id"); err != nil {
		t.Fatal(err)
	}
	if err := client.NotifyMessage(ctx, uri, "本地测试"); err != nil {
		t.Fatal(err)
	}
	if observed != len(expected) {
		t.Fatalf("sent %d requests, want %d", observed, len(expected))
	}
}

func TestSelfHostedRejectsUnsafeOriginAndMalformedCredentials(t *testing.T) {
	for _, invalid := range []string{
		"http://192.168.50.1:8787", "https://user:pass@relay.example.com", "https://relay.example.com/v1/call",
		"https://api.push.apple.com", "https://api.sandbox.push.apple.com", "https://push.yakteam.com",
		"https://relay.example.com?token=some-value", "https://relay.example.com#ignored", "http://localhost.evil.test",
	} {
		if _, err := NewSelfHosted(invalid, sidecarTestKey); err == nil {
			t.Errorf("accepted unsafe or ambiguous sidecar URL %q", invalid)
		}
	}
	for _, invalid := range []string{"short", strings.Repeat("k", 257), sidecarTestKey + "\n"} {
		if _, err := NewSelfHosted("https://relay.example.com", invalid); err == nil {
			t.Error("accepted invalid sidecar key")
		}
	}
	if _, err := NewSelfHosted("https://relay.example.com:8443", sidecarTestKey); err != nil {
		t.Fatalf("rejected HTTPS sidecar: %v", err)
	}
}

func TestSelfHostedDoesNotRedirectSensitiveMessages(t *testing.T) {
	client, err := NewSelfHosted("https://relay.example.com", sidecarTestKey)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://example.invalid/steal"}},
			Body:       io.NopCloser(strings.NewReader("unexpected authentication or message response")),
		}, nil
	})
	err = client.NotifyMessage(t.Context(), "sip:sender@192.168.50.1", "configured source message")
	if calls != 1 || err == nil || err.Error() != "YakPhone push relay returned HTTP 307" {
		t.Fatalf("followed redirect or included response body: calls=%d err=%v", calls, err)
	}
}

func TestManagedRelayCannotAccidentallySendSMS(t *testing.T) {
	client := testClient(t)
	if client.SupportsMessage() {
		t.Fatal("existing managed relay configuration unexpectedly allows SMS")
	}
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("managed relay sent an SMS notification")
		return nil, nil
	})
	if err := client.NotifyMessage(t.Context(), "sip:sender@192.168.50.1", "test"); err == nil {
		t.Fatal("managed relay silently accepted SMS")
	}
}
