package server

import (
	"net/http"
	"testing"
)

func TestEmbeddedFICCIDCardSettings(t *testing.T) {
	test := newSettingsAPITest(t)
	const withF = "898600F1234567890123"
	const lower = "898600f1234567890123"
	const numeric = "8986001234567890123"
	for id, apn := range map[string]string{lower: "first", numeric: "second"} {
		r := test.request(t, http.MethodPut, "/api/cards/"+id+"/policy", `{"apn":"`+apn+`"}`)
		if r.Code != http.StatusOK {
			t.Fatalf("save %s: %d %s", id, r.Code, r.Body)
		}
	}
	for id, apn := range map[string]string{lower: "first", withF: "first", numeric: "second"} {
		r := test.request(t, http.MethodGet, "/api/cards/"+id+"/policy", "")
		if r.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", id, r.Code, r.Body)
		}
		policy := decodeSettingsResponse(t, r)["data"].(map[string]any)
		if policy["apn"] != apn || (id == lower && policy["iccid"] != withF) {
			t.Fatalf("wrong policy for %s: %#v", id, policy)
		}
		r = test.request(t, http.MethodGet, "/api/cards/"+id+"/apns", "")
		if r.Code != http.StatusOK {
			t.Fatalf("read APNs for %s: %d %s", id, r.Code, r.Body)
		}
	}
	for _, id := range []string{numeric + "F", withF + "f", "898600F123456789012", "888600F1234567890123", "898600F123F567890123"} {
		if validICCID(id) {
			t.Errorf("accepted invalid card key %s", id)
		}
	}
}
