package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"vocat/internal/device"
	"vocat/internal/store"
)

func TestLocalVoiceSIMPolicyIsPerCard(t *testing.T) {
	ctx := context.Background()
	db := newRegionTestStore(t)
	client := &fakeModemClient{}
	manager := newRegionTestManager(t, client)
	s := device.Snapshot{DeviceID: regionTestDeviceID, SIMReady: true, ICCID: "898600000001F0000001", IMSI: "460001234567890"}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("vocat:voice:v1:"+s.ICCID+":"+s.IMSI)))
	t.Setenv("VOCAT_VOICE_SIM_SHA256", "not-a-key,"+key)
	if reason, voiceOnly := device.CellularRadioPolicy(&s); reason != "" || !voiceOnly {
		t.Fatal("selected card is unavailable")
	}
	if device.RegionBlockReason(s.IMSI) == "" {
		t.Fatal("outbound restrictions changed")
	}
	if err := db.UpsertCardPolicy(ctx, store.CardPolicy{ICCID: s.ICCID, Source: "manual", CustomPhoneNumber: "12345"}); err != nil {
		t.Fatal(err)
	}
	enforceCardRegion(ctx, regionTestLogger(), db, manager, s.DeviceID, &s)
	enforceDefaultSafeCardPolicy(ctx, regionTestLogger(), db, manager, s.DeviceID, &s)
	p, err := db.CardPolicy(ctx, s.ICCID)
	if err != nil || p.Source != "manual" || p.AirplaneEnabled || p.VoWiFiEnabled || p.NetworkEnabled || p.CustomPhoneNumber != "12345" {
		t.Fatalf("unexpected user policy %v", err)
	}
	s.FlightMode = true
	p.AirplaneEnabled = true
	if err := db.UpsertCardPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	enforceCardRegion(ctx, regionTestLogger(), db, manager, s.DeviceID, &s)
	if p, err = db.CardPolicy(ctx, s.ICCID); err != nil || !p.AirplaneEnabled || p.Source != "manual" {
		t.Fatal("manual flight mode overwritten")
	}
	for _, other := range []device.Snapshot{
		{SIMReady: true, IMSI: s.IMSI, ICCID: "898600000001F0000002"},
		{SIMReady: true, IMSI: "460011234567890", ICCID: s.ICCID},
		{SIMReady: true, IMSI: s.IMSI},
		{SIMReady: false, IMSI: s.IMSI, ICCID: s.ICCID},
	} {
		if reason, voice := device.CellularRadioPolicy(&other); voice || reason == "" {
			t.Fatal("unverified card inherited policy")
		}
	}
	s.ICCID = "898600000001F0000002"
	enforceCardRegion(ctx, regionTestLogger(), db, manager, s.DeviceID, &s)
	if p, err = db.CardPolicy(ctx, s.ICCID); err != nil || !p.AirplaneEnabled || p.Source != cardPolicySourceRegionBlock {
		t.Fatal("unlisted card default changed")
	}
	client.assertExhausted(t)
}
