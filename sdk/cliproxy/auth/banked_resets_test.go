package auth

import (
	"errors"
	"testing"
	"time"
)

const codexCreditsBody = `{"credits":[
	{"id":"later","reset_type":"codex_rate_limits","status":"available","expires_at":"2026-12-26T10:00:00Z"},
	{"id":"soon","reset_type":"codex_rate_limits","status":"available","expires_at":"2026-12-24T10:00:00.5Z"},
	{"id":"open-end","reset_type":"codex_rate_limits","status":"available","expires_at":null},
	{"id":"spent","reset_type":"codex_rate_limits","status":"redeemed","expires_at":"2026-12-24T09:00:00Z"},
	{"id":"other","reset_type":"something_else","status":"available","expires_at":"2026-12-24T09:00:00Z"}
],"available_count":3}`

func bankedResetIDs(snapshot *BankedResetSnapshot) []string {
	ids := make([]string, 0, len(snapshot.Resets))
	for _, reset := range snapshot.Resets {
		ids = append(ids, reset.ID)
	}
	return ids
}

func TestParseCodexBankedResets(t *testing.T) {
	observedAt := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	snapshot, errParse := ParseBankedResets("codex", []byte(codexCreditsBody), observedAt)
	if errParse != nil {
		t.Fatalf("ParseBankedResets() error = %v", errParse)
	}
	if got := bankedResetIDs(snapshot); len(got) != 3 || got[0] != "later" || got[1] != "soon" || got[2] != "open-end" {
		t.Fatalf("resets = %v", got)
	}

	expiry := time.Date(2026, 12, 24, 10, 0, 0, 500_000_000, time.UTC)
	const lead = 5 * time.Minute
	for name, tc := range map[string]struct {
		now  time.Time
		want string
	}{
		"before the lead": {expiry.Add(-lead - time.Second), ""},
		"at the lead":     {expiry.Add(-lead), "soon"},
		"just before":     {expiry.Add(-time.Second), "soon"},
		"expired":         {expiry, ""},
	} {
		got := ""
		for _, reset := range snapshot.ExpiringWithin(tc.now, lead) {
			got += reset.ID
		}
		if got != tc.want {
			t.Errorf("%s: ExpiringWithin() = %q, want %q", name, got, tc.want)
		}
	}
	if snapshot.NeedsRead(expiry.Add(-time.Second), 24*time.Hour) {
		t.Error("NeedsRead() = true before anything expired")
	}
	if !snapshot.NeedsRead(expiry, 24*time.Hour) {
		t.Error("NeedsRead() = false after a reset expired")
	}
	if !snapshot.NeedsRead(observedAt.Add(time.Minute), time.Minute) {
		t.Error("NeedsRead() = false at the maximum age")
	}
}

func TestParseClaudeBankedResets(t *testing.T) {
	body := `{"five_hour":{"utilization":40},"cedar_ember":{"eligible":true,"grants":[
		{"id":"usable","resets_total":2,"resets_left":2,"ends_at":"2026-12-24T10:00:00+00:00"},
		{"id":"empty","resets_total":1,"resets_left":0,"ends_at":"2026-12-24T09:00:00Z"},
		{"id":"paused","resets_total":1,"resets_left":1,"paused":true,"ends_at":"2026-12-24T09:00:00Z"},
		{"id":"future","resets_total":1,"resets_left":1,"starts_at":"2026-12-24T09:59:00Z","ends_at":"2026-12-24T09:59:30Z"}
	]}}`
	snapshot, errParse := ParseBankedResets("claude", []byte(body), time.Now())
	if errParse != nil {
		t.Fatalf("ParseBankedResets() error = %v", errParse)
	}
	if got := bankedResetIDs(snapshot); len(got) != 2 || got[0] != "usable" || got[1] != "future" {
		t.Fatalf("resets = %v", got)
	}
	expiring := snapshot.ExpiringWithin(time.Date(2026, 12, 24, 9, 56, 0, 0, time.UTC), 5*time.Minute)
	if len(expiring) != 1 || expiring[0].ID != "usable" || expiring[0].Left != 2 {
		t.Fatalf("ExpiringWithin() = %+v", expiring)
	}

	ineligible, errIneligible := ParseBankedResets("claude", []byte(`{"cedar_ember":{"eligible":false,"grants":[{"id":"a","resets_left":1}]}}`), time.Now())
	if errIneligible != nil || len(ineligible.Resets) != 0 {
		t.Fatalf("ineligible account = %+v, %v", ineligible, errIneligible)
	}
}

func TestParseBankedResetsRejectsOtherResponses(t *testing.T) {
	for _, tc := range []struct{ provider, body string }{
		{"codex", `<html>`},
		{"codex", `{"detail":"nope"}`},
		{"claude", `{"five_hour":{"utilization":1}}`},
		{"claude", `{"cedar_ember":null}`},
	} {
		if _, errParse := ParseBankedResets(tc.provider, []byte(tc.body), time.Now()); !errors.Is(errParse, ErrNoBankedResets) {
			t.Errorf("%s %s: error = %v, want ErrNoBankedResets", tc.provider, tc.body, errParse)
		}
	}
}

func TestManagerBankedResets(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	readAt := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	if !manager.SetBankedResets("a", &BankedResetSnapshot{ObservedAt: readAt}) || manager.BankedResets("a") == nil {
		t.Fatal("first snapshot was not stored")
	}
	if manager.SetBankedResets("a", &BankedResetSnapshot{ObservedAt: readAt.Add(-time.Second)}) {
		t.Fatal("an older snapshot replaced a newer one")
	}
	usedAt := readAt.Add(time.Minute)
	manager.InvalidateBankedResets("a", usedAt)
	if manager.BankedResets("a") != nil {
		t.Fatal("snapshot survived the invalidation")
	}
	if manager.SetBankedResets("a", &BankedResetSnapshot{ObservedAt: usedAt.Add(-time.Second)}) {
		t.Fatal("a read from before the invalidation was stored")
	}
	if !manager.SetBankedResets("a", &BankedResetSnapshot{ObservedAt: usedAt}) {
		t.Fatal("a read from after the invalidation was rejected")
	}
	manager.RetainBankedResets(func(string) bool { return false })
	if manager.BankedResets("a") != nil {
		t.Fatal("snapshot of a removed credential was kept")
	}
}

func TestQuotaObservationFromUsage(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	reset := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	for provider, body := range map[string]string{
		"codex": `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,
			"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":1798117200},
			"secondary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_at":1798117200}},
			"credits":{"has_credits":false,"unlimited":false,"balance":null}}`,
		"claude": `{"five_hour":{"utilization":0,"resets_at":"2026-12-24T13:00:00Z"},"seven_day":{"utilization":12.0,"resets_at":"2026-12-24T13:00:00Z"},"seven_day_opus":null}`,
	} {
		observation, ok := QuotaObservationFromUsage(provider, []byte(body), now)
		if !ok || !observation.ObservedAt.Equal(now) {
			t.Fatalf("%s: observation = %+v, %v", provider, observation, ok)
		}
		windows := QuotaWindowsForAuth(&Auth{Provider: provider, Quota: QuotaState{ObservedAt: now, Signals: observation.Signals}})
		if len(windows) != 2 {
			t.Fatalf("%s: windows = %+v", provider, windows)
		}
		used := map[time.Duration]float64{}
		for _, window := range windows {
			if window.UsedPercent == nil || !window.ResetAt.Equal(reset) {
				t.Fatalf("%s: window = %+v", provider, window)
			}
			used[window.Duration] = *window.UsedPercent
		}
		if used[5*time.Hour] != 0 || used[7*24*time.Hour] != 12 {
			t.Fatalf("%s: used percent = %v", provider, used)
		}
	}
	if _, ok := QuotaObservationFromUsage("codex", []byte(`{"rate_limit":null}`), now); ok {
		t.Fatal("a response without windows gave an observation")
	}
}
