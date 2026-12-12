package yakpush

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestCallbackOnlyRotatesIntendedVoIPToken(t *testing.T) {
	s := receiverTestSettings(t, true)
	ackReceiverSettings(t, s)
	if err := s.EnableReceivers("https://push.example.org:55550"); err != nil {
		t.Fatal(err)
	}
	added := addTestReceiver(t, s, 2, ReceiverOptions{Name: "Other", SMSEnabled: true, CallsEnabled: true})
	before := receiverSnapshot(t, s)
	rev := s.SMSRevision()
	urlFor := func(id, action string) string {
		t.Helper()
		result, err := s.ReceiverAction(id, action)
		if err != nil {
			t.Fatal(err)
		}
		return result.CallbackURL
	}
	path := urlFor("primary", "copy")
	other := urlFor(added.ID, "copy")
	if path == other || urlFor("primary", "copy") != path || !strings.HasPrefix(path, "https://push.example.org:55550/yak/token/primary/") {
		t.Fatal("bad callback identity")
	}
	newToken := fakeReceiverExport(4).Token
	body := `{"voip_token":"` + newToken + `"}`
	post := func(method, url, ct, data string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(data))
		req.Header.Set("Content-Type", ct)
		out := httptest.NewRecorder()
		s.callback(out, req)
		if out.Code != want || out.Header().Get("Cache-Control") != "no-store" || strings.Contains(out.Body.String(), newToken) || strings.Contains(out.Body.String(), url) {
			t.Fatalf("unexpected callback response status %d, want %d", out.Code, want)
		}
	}
	const jsonCT = "application/json"
	post("GET", path, jsonCT, body, 404)
	post("POST", path, "text/plain", body, 404)
	for _, bad := range []string{path + "?a", path + "?", path + "/extra", path + "x", path[:len(path)-1], strings.Replace(path, "/primary/", "/"+added.ID+"/", 1), strings.Replace(path, "/token/", "/%74oken/", 1), "https://push.example.org/api/settings/yak-push"} {
		post("POST", bad, jsonCT, body, 404)
	}
	for _, bad := range []string{`null`, `{}`, `{"voip_token":"1234"}`, body + body, body + strings.Repeat(" ", 2048), strings.Replace(body, "voip_token", "VOIP_TOKEN", 1), strings.Replace(body, newToken, strings.Repeat("z", 64), 1), strings.Replace(body, newToken, before.Devices[1].Config.Token, 1), strings.Replace(body, newToken, before.Devices[0].Config.AlertToken, 1), `{"alert_token":"oops",` + body[1:], `{"voip_token":"x",` + body[1:]} {
		post("POST", path, jsonCT, bad, 404)
	}
	if receiverSnapshot(t, s).Devices[0].Config != before.Devices[0].Config {
		t.Fatal("invalid request mutated credentials")
	}
	post("POST", path, jsonCT+"; charset=utf-8", body, 200)
	saved := receiverSnapshot(t, s)
	post("POST", path, jsonCT, body, 200)
	if receiverSnapshot(t, s).Revision != saved.Revision {
		t.Fatal("duplicate update rewrote registry")
	}
	want := before.Devices[0].Config
	want.Token = newToken
	if saved.Devices[0].Config != want || saved.Devices[1].Config != before.Devices[1].Config || saved.Devices[0].Tag != before.Devices[0].Tag || s.SMSRevision() != rev || s.View().State != "ready" || s.View().MaskedConfig.Token != maskDeviceToken(newToken) {
		t.Fatal("update changed wrong channel or invalidated SIP queue")
	}
	v, err := s.Receivers()
	if err != nil || v.CallbackURL != "" || v.Devices[0].LastReport == "" || v.Devices[1].LastReport != "" {
		t.Fatal("bad public view")
	}
	s, err = OpenSettings(s.directory, netip.Addr{})
	if err != nil || s.EnableReceivers("https://push.example.org:55550") != nil {
		t.Fatal("restart")
	}
	if urlFor("primary", "copy") != path || receiverSnapshot(t, s).Devices[0].Config != want {
		t.Fatal("lost callback after restart")
	}
	fresh := urlFor("primary", "rotate")
	post("POST", path, jsonCT, body, 404)
	post("POST", fresh, jsonCT, body, 200)
	urlFor("primary", "revoke")
	post("POST", fresh, jsonCT, body, 404)
	urlFor(added.ID, "remove")
	post("POST", other, jsonCT, body, 404)
}

func TestCallbackScope(t *testing.T) {
	s := receiverTestSettings(t, true)
	for _, raw := range []string{"http://example.org", "https://example.org?key=test", "https://example.org/path", "https://example.org#fragment", "https://name@example.org"} {
		if s.EnableReceivers(raw) == nil {
			t.Fatal("bad origin accepted")
		}
	}
	if err := s.EnableReceivers("https://push.example.org"); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"", ":0", "127.0.0.1:0", "0.0.0.0:8088", "192.0.2.3:8088"} {
		if s.ServeCallback(t.Context(), addr) == nil {
			t.Fatal("invalid or externally bound listener accepted")
		}
	}
}
