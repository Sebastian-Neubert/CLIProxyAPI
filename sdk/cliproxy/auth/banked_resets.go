package auth

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// BankedReset is one saved manual reset of a subscription that upstream still
// accepts.
type BankedReset struct {
	// ID is the upstream credit (Codex) or grant (Claude) identifier.
	ID string
	// Left is how often the reset can still be used.
	Left int64
	// StartsAt and ExpiresAt bound the validity. Zero means no bound.
	StartsAt  time.Time
	ExpiresAt time.Time
}

// BankedResetSnapshot is the last known list of manual resets of a credential.
type BankedResetSnapshot struct {
	// ObservedAt is when the upstream read started.
	ObservedAt time.Time
	// Payload is the upstream JSON: the reset credit list for Codex and the
	// cedar_ember block for Claude.
	Payload json.RawMessage
	// Resets lists the resets that can be used before they expire.
	Resets []BankedReset
}

// ErrNoBankedResets reports a response without a list of manual resets, which is
// what accounts outside the upstream program get.
var ErrNoBankedResets = errors.New("response has no list of manual resets")

// ParseBankedResets reads the manual resets out of an upstream response: the
// wham/rate-limit-reset-credits body for Codex and the oauth/usage body
// requested with cedar_ember=1 for Claude.
func ParseBankedResets(provider string, body []byte, observedAt time.Time) (*BankedResetSnapshot, error) {
	if !json.Valid(body) {
		return nil, ErrNoBankedResets
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		return parseCodexBankedResets(body, observedAt)
	case "claude":
		return parseClaudeBankedResets(body, observedAt)
	default:
		return nil, fmt.Errorf("banked resets: unsupported provider %q", provider)
	}
}

func parseCodexBankedResets(body []byte, observedAt time.Time) (*BankedResetSnapshot, error) {
	root := ojson.ParseBytes(body)
	credits := root.Get("credits")
	if !credits.IsArray() && root.Get("available_count").Type != ojson.Number {
		return nil, ErrNoBankedResets
	}
	snapshot := &BankedResetSnapshot{ObservedAt: observedAt, Payload: json.RawMessage(root.Raw)}
	for _, credit := range credits.Array() {
		id := strings.TrimSpace(credit.Get("id").String())
		if id == "" || credit.Get("reset_type").String() != "codex_rate_limits" || credit.Get("status").String() != "available" {
			continue
		}
		snapshot.Resets = append(snapshot.Resets, BankedReset{
			ID:        id,
			Left:      1,
			ExpiresAt: parseBankedResetTime(credit.Get("expires_at")),
		})
	}
	return snapshot, nil
}

func parseClaudeBankedResets(body []byte, observedAt time.Time) (*BankedResetSnapshot, error) {
	block := ojson.GetBytes(body, "cedar_ember")
	if !block.IsObject() || !block.Get("eligible").IsBool() {
		return nil, ErrNoBankedResets
	}
	snapshot := &BankedResetSnapshot{ObservedAt: observedAt, Payload: json.RawMessage(block.Raw)}
	if !block.Get("eligible").Bool() {
		return snapshot, nil
	}
	for _, grant := range block.Get("grants").Array() {
		id := strings.TrimSpace(grant.Get("id").String())
		left := grant.Get("resets_left").Int()
		if id == "" || left <= 0 || grant.Get("paused").Bool() {
			continue
		}
		snapshot.Resets = append(snapshot.Resets, BankedReset{
			ID:        id,
			Left:      left,
			StartsAt:  parseBankedResetTime(grant.Get("starts_at")),
			ExpiresAt: parseBankedResetTime(grant.Get("ends_at")),
		})
	}
	return snapshot, nil
}

func parseBankedResetTime(value ojson.Result) time.Time {
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(value.String()))
	if errParse != nil {
		return time.Time{}
	}
	return parsed
}

// ExpiringWithin returns the resets that expire within lead of now. Resets
// without an expiry never match.
func (s *BankedResetSnapshot) ExpiringWithin(now time.Time, lead time.Duration) []BankedReset {
	if s == nil {
		return nil
	}
	var expiring []BankedReset
	for _, reset := range s.Resets {
		if reset.ExpiresAt.IsZero() || !now.Before(reset.ExpiresAt) || now.Before(reset.ExpiresAt.Add(-lead)) || now.Before(reset.StartsAt) {
			continue
		}
		expiring = append(expiring, reset)
	}
	return expiring
}

// NeedsRead reports whether the snapshot is missing, older than maxAge, or
// lists a reset that has expired since.
func (s *BankedResetSnapshot) NeedsRead(now time.Time, maxAge time.Duration) bool {
	if s == nil || now.Sub(s.ObservedAt) >= maxAge {
		return true
	}
	for _, reset := range s.Resets {
		if reset.ExpiresAt.After(s.ObservedAt) && !reset.ExpiresAt.After(now) {
			return true
		}
	}
	return false
}

// bankedResetStore keeps the manual resets by credential ID. They live beside
// the credentials so that re-registering a credential does not lose them.
type bankedResetStore struct {
	mu     sync.Mutex
	byAuth map[string]bankedResetEntry
}

type bankedResetEntry struct {
	snapshot      *BankedResetSnapshot
	invalidatedAt time.Time
}

// BankedResets returns the last known manual resets of a credential, or nil.
// Callers must not modify the snapshot.
func (m *Manager) BankedResets(authID string) *BankedResetSnapshot {
	if m == nil {
		return nil
	}
	m.bankedResets.mu.Lock()
	defer m.bankedResets.mu.Unlock()
	return m.bankedResets.byAuth[authID].snapshot
}

// SetBankedResets stores a snapshot unless a newer one is known or the
// credential was invalidated after the read of this snapshot started.
func (m *Manager) SetBankedResets(authID string, snapshot *BankedResetSnapshot) bool {
	if m == nil || authID == "" || snapshot == nil {
		return false
	}
	m.bankedResets.mu.Lock()
	defer m.bankedResets.mu.Unlock()
	entry := m.bankedResets.byAuth[authID]
	if snapshot.ObservedAt.Before(entry.invalidatedAt) ||
		(entry.snapshot != nil && snapshot.ObservedAt.Before(entry.snapshot.ObservedAt)) {
		return false
	}
	entry.snapshot = snapshot
	if m.bankedResets.byAuth == nil {
		m.bankedResets.byAuth = make(map[string]bankedResetEntry)
	}
	m.bankedResets.byAuth[authID] = entry
	return true
}

// InvalidateBankedResets drops the snapshot of a credential whose resets may
// have been used at the given time, so that they are read again.
func (m *Manager) InvalidateBankedResets(authID string, at time.Time) {
	if m == nil || authID == "" {
		return
	}
	m.bankedResets.mu.Lock()
	defer m.bankedResets.mu.Unlock()
	if m.bankedResets.byAuth == nil {
		m.bankedResets.byAuth = make(map[string]bankedResetEntry)
	}
	m.bankedResets.byAuth[authID] = bankedResetEntry{invalidatedAt: at}
}

// BankedResetsInvalidatedAt returns when the resets of a credential were last
// invalidated, or zero.
func (m *Manager) BankedResetsInvalidatedAt(authID string) time.Time {
	if m == nil {
		return time.Time{}
	}
	m.bankedResets.mu.Lock()
	defer m.bankedResets.mu.Unlock()
	return m.bankedResets.byAuth[authID].invalidatedAt
}

// RetainBankedResets forgets every credential that keep rejects.
func (m *Manager) RetainBankedResets(keep func(authID string) bool) {
	if m == nil {
		return
	}
	m.bankedResets.mu.Lock()
	defer m.bankedResets.mu.Unlock()
	for authID := range m.bankedResets.byAuth {
		if !keep(authID) {
			delete(m.bankedResets.byAuth, authID)
		}
	}
}

// QuotaObservationFromUsage converts an upstream usage response (Codex
// wham/usage, Claude oauth/usage) into the same signals the response headers
// of a model request carry. It reports false when the body has no window.
func QuotaObservationFromUsage(provider string, body []byte, observedAt time.Time) (QuotaObservation, bool) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	headers := make(http.Header)
	switch provider {
	case "codex":
		codexUsageHeaders(headers, ojson.ParseBytes(body))
	case "claude":
		claudeUsageHeaders(headers, ojson.ParseBytes(body))
	}
	if len(headers) == 0 {
		return QuotaObservation{}, false
	}
	signals := collectQuotaSignals(provider, headers)
	return QuotaObservation{Provider: provider, ObservedAt: observedAt, Signals: signals}, len(signals) > 0
}

func codexUsageHeaders(headers http.Header, usage ojson.Result) {
	for _, name := range []string{"Primary", "Secondary"} {
		window := usage.Get("rate_limit." + strings.ToLower(name) + "_window")
		if window.Get("used_percent").Type != ojson.Number {
			continue
		}
		prefix := "X-Codex-" + name + "-"
		headers.Set(prefix+"Used-Percent", window.Get("used_percent").Raw)
		if seconds := window.Get("limit_window_seconds").Int(); seconds > 0 {
			headers.Set(prefix+"Window-Minutes", strconv.FormatInt(seconds/60, 10))
		}
		if resetAt := window.Get("reset_at").Int(); resetAt > 0 {
			headers.Set(prefix+"Reset-At", strconv.FormatInt(resetAt, 10))
		}
	}
	if len(headers) == 0 {
		return
	}
	for name, path := range map[string]string{
		"X-Codex-Plan-Type":           "plan_type",
		"X-Codex-Allowed":             "rate_limit.allowed",
		"X-Codex-Limit-Reached":       "rate_limit.limit_reached",
		"X-Codex-Credits-Has-Credits": "credits.has_credits",
		"X-Codex-Credits-Unlimited":   "credits.unlimited",
		"X-Codex-Credits-Balance":     "credits.balance",
	} {
		if value := usage.Get(path); value.Exists() && value.Type != ojson.Null {
			headers.Set(name, value.String())
		}
	}
}

func claudeUsageHeaders(headers http.Header, usage ojson.Result) {
	for name, key := range map[string]string{"5h": "five_hour", "7d": "seven_day"} {
		window := usage.Get(key)
		if window.Get("utilization").Type != ojson.Number {
			continue
		}
		// The usage endpoint reports percent, the response headers a fraction.
		percent := window.Get("utilization").Float()
		if math.IsNaN(percent) || percent < 0 {
			continue
		}
		prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
		headers.Set(prefix+"Utilization", strconv.FormatFloat(percent/100, 'f', -1, 64))
		status := "allowed"
		if percent >= 100 {
			status = "rejected"
		}
		headers.Set(prefix+"Status", status)
		if resetAt := parseBankedResetTime(window.Get("resets_at")); !resetAt.IsZero() {
			headers.Set(prefix+"Reset", strconv.FormatInt(resetAt.Unix(), 10))
		}
	}
}
