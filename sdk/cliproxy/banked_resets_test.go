package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type bankedResetCall struct {
	auth, account, method, target, body string
	header                              http.Header
}

// bankedResetUpstream is an executor whose HttpRequest answers like upstream.
type bankedResetUpstream struct {
	provider string
	answer   func(call bankedResetCall) (int, string, error)

	mu    sync.Mutex
	calls []bankedResetCall
}

func (u *bankedResetUpstream) Identifier() string { return u.provider }

func (u *bankedResetUpstream) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (u *bankedResetUpstream) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (u *bankedResetUpstream) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (u *bankedResetUpstream) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (u *bankedResetUpstream) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	account, _ := auth.Metadata["account_id"].(string)
	call := bankedResetCall{auth: auth.ID, account: account, method: req.Method, target: req.URL.String(), header: req.Header.Clone()}
	if req.Body != nil {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		call.body = string(body)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, call)
	status, body, errAnswer := u.answer(call)
	if errAnswer != nil {
		return nil, &url.Error{Op: req.Method, URL: call.target, Err: errAnswer}
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// take returns the calls since the last take.
func (u *bankedResetUpstream) take() []bankedResetCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	calls := u.calls
	u.calls = nil
	return calls
}

func postCalls(calls []bankedResetCall) []bankedResetCall {
	var posts []bankedResetCall
	for _, call := range calls {
		if call.method == http.MethodPost {
			posts = append(posts, call)
		}
	}
	return posts
}

type bankedResetHarness struct {
	t        *testing.T
	manager  *coreauth.Manager
	keeper   *bankedResetKeeper
	upstream *bankedResetUpstream
	now      time.Time
}

func newBankedResetHarness(t *testing.T, cfg *config.Config, answer func(bankedResetCall) (int, string, error), auths ...*coreauth.Auth) *bankedResetHarness {
	t.Helper()
	h := &bankedResetHarness{t: t, manager: coreauth.NewManager(nil, nil, nil), now: time.Now().UTC().Truncate(time.Second)}
	h.upstream = &bankedResetUpstream{provider: auths[0].Provider, answer: answer}
	h.manager.RegisterExecutor(h.upstream)
	h.manager.SetConfig(cfg)
	for _, auth := range auths {
		if _, errRegister := h.manager.Register(coreauth.WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatalf("Register(%s): %v", auth.ID, errRegister)
		}
	}
	h.keeper = newBankedResetKeeper(h.manager, func() *config.Config { return cfg })
	h.keeper.now = func() time.Time { return h.now }
	return h
}

// tickAt runs one tick at the given time and returns the requests it caused.
func (h *bankedResetHarness) tickAt(now time.Time) []bankedResetCall {
	h.t.Helper()
	h.now = now
	h.keeper.tick(context.Background())
	h.keeper.wg.Wait()
	return h.upstream.take()
}

func codexLogin(id string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "codex", "access_token": "token-" + id, "account_id": "account-1"}}
}

func claudeLogin(id string, metadata map[string]any) *coreauth.Auth {
	merged := map[string]any{"type": "claude", "access_token": "token-" + id}
	for key, value := range metadata {
		merged[key] = value
	}
	return &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive, Metadata: merged}
}

func codexCredits(expiresAt ...time.Time) string {
	doc := ojson.NewDocString(`{"credits":[]}`)
	for index, expiry := range expiresAt {
		_ = doc.Set("credits.-1", map[string]any{
			"id": "credit-" + string(rune('a'+index)), "reset_type": "codex_rate_limits", "status": "available",
			"expires_at": expiry.Format(time.RFC3339),
		})
	}
	_ = doc.Set("available_count", len(expiresAt))
	return doc.String()
}

const codexUsageAfterReset = `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":4102444800},"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_at":4102444800}}}`

func TestBankedResetsUseCodexCreditFiveMinutesBeforeExpiry(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	expiry := start.Add(25 * time.Minute)
	later := start.Add(48 * time.Hour)
	used := false
	h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		switch {
		case call.target == codexUsageURL:
			return http.StatusOK, codexUsageAfterReset, nil
		case call.method == http.MethodPost:
			used = true
			return http.StatusOK, `{"code":"reset","windows_reset":2}`, nil
		case used:
			return http.StatusOK, codexCredits(later), nil
		default:
			return http.StatusOK, codexCredits(expiry, later), nil
		}
	}, codexLogin("codex-a"))

	calls := h.tickAt(start)
	if len(calls) != 1 || calls[0].method != http.MethodGet || calls[0].target != codexResetCreditsURL {
		t.Fatalf("first tick calls = %+v", calls)
	}
	if got := calls[0].header.Get("Chatgpt-Account-Id"); got != "account-1" {
		t.Fatalf("account header = %q", got)
	}
	if !coreauth.IsCodexClientUserAgent(calls[0].header.Get("User-Agent")) {
		t.Fatalf("User-Agent %q would select a nested SIWC token", calls[0].header.Get("User-Agent"))
	}
	if snapshot := h.manager.BankedResets("codex-a"); snapshot == nil || len(snapshot.Resets) != 2 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if calls = h.tickAt(expiry.Add(-5*time.Minute - time.Second)); len(calls) != 0 {
		t.Fatalf("calls before the lead = %+v", calls)
	}

	calls = h.tickAt(expiry.Add(-5 * time.Minute))
	if len(calls) != 3 || calls[0].target != codexResetCreditsURL+"/consume" || calls[1].target != codexResetCreditsURL || calls[2].target != codexUsageURL {
		t.Fatalf("calls at the lead = %+v", calls)
	}
	if got := ojson.Get(calls[0].body, "credit_id").String(); got != "credit-a" {
		t.Fatalf("credit_id = %q", got)
	}
	if ojson.Get(calls[0].body, "redeem_request_id").String() == "" {
		t.Fatal("request has no redeem_request_id")
	}
	if snapshot := h.manager.BankedResets("codex-a"); snapshot == nil || len(snapshot.Resets) != 1 {
		t.Fatalf("snapshot after the use = %+v", snapshot)
	}
	auth, _ := h.manager.GetByID("codex-a")
	windows := coreauth.QuotaWindowsForAuth(auth)
	if len(windows) != 2 || windows[0].UsedPercent == nil || *windows[0].UsedPercent != 0 {
		t.Fatalf("quota windows after the use = %+v", windows)
	}
	if calls = h.tickAt(expiry.Add(-3 * time.Minute)); len(calls) != 0 {
		t.Fatalf("calls after the use = %+v", calls)
	}
}

func TestBankedResetsRetryUntilExpiry(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	expiry := start.Add(5 * time.Minute)
	var answer func() (int, string, error)
	h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		if call.method == http.MethodPost {
			return answer()
		}
		return http.StatusOK, codexCredits(expiry), nil
	}, codexLogin("codex-a"))
	h.tickAt(start)

	requestID := func(at time.Duration) string {
		t.Helper()
		posts := postCalls(h.tickAt(start.Add(at)))
		if len(posts) != 1 {
			t.Fatalf("attempts at %s = %+v", at, posts)
		}
		return ojson.Get(posts[0].body, "redeem_request_id").String()
	}

	answer = func() (int, string, error) { return 0, "", errors.New("connection reset") }
	lost := requestID(0)
	if posts := postCalls(h.tickAt(start.Add(30 * time.Second))); len(posts) != 0 {
		t.Fatalf("retried too early: %+v", posts)
	}
	answer = func() (int, string, error) { return http.StatusOK, `{"code":"nothing_to_reset"}`, nil }
	if again := requestID(time.Minute); again != lost {
		t.Fatalf("request ID changed after a lost answer: %s, %s", lost, again)
	}
	if fresh := requestID(2 * time.Minute); fresh == lost {
		t.Fatal("request ID was reused after a definite refusal")
	}
	if posts := postCalls(h.tickAt(expiry)); len(posts) != 0 {
		t.Fatalf("attempt after the expiry: %+v", posts)
	}
}

func TestBankedResetsRefusalDoesNotBlockAnotherReset(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	expiry := start.Add(4 * time.Minute)
	h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		switch {
		case call.method == http.MethodGet:
			return http.StatusOK, codexCredits(expiry, expiry), nil
		case ojson.Get(call.body, "credit_id").String() == "credit-a":
			return http.StatusOK, `{"code":"nothing_to_reset"}`, nil
		default:
			return 0, "", errors.New("connection reset")
		}
	}, codexLogin("codex-a"))
	h.tickAt(start)

	for index, want := range []string{"credit-a", "credit-b", "", "", "credit-a", "credit-b"} {
		got := ""
		for _, post := range postCalls(h.tickAt(start.Add(time.Duration(index+1) * bankedResetInterval))) {
			got += ojson.Get(post.body, "credit_id").String()
		}
		if got != want {
			t.Fatalf("tick %d used %q, want %q", index+1, got, want)
		}
	}
}

func TestBankedResetsOrderAfterRefusals(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	expiry := start.Add(4 * time.Minute)
	later := expiry.Add(time.Second)
	for name, tc := range map[string]struct {
		expiries []time.Time
		want     string
	}{
		"same expiry takes turns":   {[]time.Time{expiry, expiry, expiry, expiry, expiry, expiry}, "abcdefa"},
		"earlier expiry goes first": {[]time.Time{expiry, later, later, later, later, later}, "abcdaef"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
				if call.method == http.MethodGet {
					return http.StatusOK, codexCredits(tc.expiries...), nil
				}
				return http.StatusOK, `{"code":"nothing_to_reset"}`, nil
			}, codexLogin("codex-a"))
			h.tickAt(start)
			got := ""
			for index := range len(tc.want) {
				for _, post := range postCalls(h.tickAt(start.Add(time.Duration(index+1) * bankedResetInterval))) {
					got += strings.TrimPrefix(ojson.Get(post.body, "credit_id").String(), "credit-")
				}
			}
			if got != tc.want {
				t.Fatalf("used %q, want %q", got, tc.want)
			}
			h.tickAt(later.Add(time.Second))
			if uses := h.keeper.plans["codex-a"].uses; len(uses) != 0 {
				t.Fatalf("attempts kept after the expiry: %v", uses)
			}
		})
	}
}

func TestBankedResetsForgetAReplacedAccount(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	for name, replaceDuring := range map[string]string{
		"while its list is read":  http.MethodGet,
		"while its reset is used": http.MethodPost,
		"between the requests":    "",
	} {
		t.Run(name, func(t *testing.T) {
			var h *bankedResetHarness
			replace := func() {
				replacement := codexLogin("codex-a")
				replacement.Metadata["account_id"] = "account-2"
				if _, errUpdate := h.manager.Update(coreauth.WithSkipPersist(context.Background()), replacement); errUpdate != nil {
					t.Errorf("Update: %v", errUpdate)
				}
			}
			h = newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
				if call.account == "account-2" {
					return http.StatusOK, codexCredits(), nil
				}
				if call.method == replaceDuring {
					replace()
				}
				if call.method == http.MethodPost {
					return http.StatusOK, `{"code":"reset"}`, nil
				}
				return http.StatusOK, codexCredits(start.Add(4 * time.Minute)), nil
			}, codexLogin("codex-a"))

			h.tickAt(start)
			if snapshot := h.manager.BankedResets("codex-a"); replaceDuring == http.MethodGet && snapshot != nil {
				t.Fatalf("stored the list of the old account: %s", snapshot.Payload)
			}
			if replaceDuring == http.MethodPost {
				if calls := h.tickAt(start.Add(bankedResetInterval)); len(calls) != 1 {
					t.Fatalf("calls = %+v, want only the use", calls)
				}
			}
			if replaceDuring == "" {
				replace()
			}
			calls := h.tickAt(start.Add(2 * bankedResetInterval))
			if len(calls) != 1 || calls[0].method != http.MethodGet || calls[0].account != "account-2" {
				t.Fatalf("calls after the replacement = %+v, want one read of the new account", calls)
			}
			if snapshot := h.manager.BankedResets("codex-a"); snapshot == nil || len(snapshot.Resets) != 0 {
				t.Fatalf("snapshot of the new account = %+v", snapshot)
			}
		})
	}
}

func TestBankedResetsDoNotGiveTheUsageToAReplacement(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	var h *bankedResetHarness
	h = newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		switch {
		case call.target == codexUsageURL:
			replacement := codexLogin("codex-a")
			replacement.Metadata["account_id"] = "account-2"
			if _, errUpdate := h.manager.Update(coreauth.WithSkipPersist(context.Background()), replacement); errUpdate != nil {
				t.Errorf("Update: %v", errUpdate)
			}
			return http.StatusOK, codexUsageAfterReset, nil
		case call.method == http.MethodPost:
			return http.StatusOK, `{"code":"reset"}`, nil
		default:
			return http.StatusOK, codexCredits(start.Add(4 * time.Minute)), nil
		}
	}, codexLogin("codex-a"))
	h.tickAt(start)
	if calls := h.tickAt(start.Add(bankedResetInterval)); len(calls) != 3 || calls[2].target != codexUsageURL {
		t.Fatalf("calls = %+v, want the use, the list and the usage", calls)
	}
	auth, _ := h.manager.GetByID("codex-a")
	if len(auth.Quota.Signals) != 0 {
		t.Fatalf("the new account got the usage of the old one: %v", auth.Quota.Signals)
	}
}

func TestBankedResetsForgetAReplacedLoginWithoutIdentity(t *testing.T) {
	ctx := coreauth.WithSkipPersist(context.Background())
	for name, replace := range map[string]func(*coreauth.Manager, *coreauth.Auth) error{
		"updated": func(manager *coreauth.Manager, replacement *coreauth.Auth) error {
			_, errUpdate := manager.Update(ctx, replacement)
			return errUpdate
		},
		"deleted and imported again": func(manager *coreauth.Manager, replacement *coreauth.Auth) error {
			manager.Remove(ctx, "claude-a")
			_, errRegister := manager.Register(ctx, replacement)
			return errRegister
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now().UTC().Truncate(time.Second)
			grants := `[{"id":"grant_1","resets_left":1,"ends_at":"` + start.Add(4*time.Minute).Format(time.RFC3339) + `"}]`
			h := newBankedResetHarness(t, &config.Config{}, func(bankedResetCall) (int, string, error) {
				return http.StatusOK, `{"cedar_ember":{"eligible":true,"grants":` + grants + `}}`, nil
			}, claudeLogin("claude-a", nil))
			h.tickAt(start)

			grants = `[]`
			if errReplace := replace(h.manager, claudeLogin("claude-a", map[string]any{"access_token": "token-b"})); errReplace != nil {
				t.Fatalf("replace: %v", errReplace)
			}
			if calls := h.tickAt(start.Add(bankedResetInterval)); len(calls) != 1 || calls[0].target != claudeResetsURL {
				t.Fatalf("calls after the replacement = %+v, want one read", calls)
			}
			if snapshot := h.manager.BankedResets("claude-a"); snapshot == nil || len(snapshot.Resets) != 0 {
				t.Fatalf("snapshot of the new login = %+v", snapshot)
			}
		})
	}
}

func TestBankedResetsUseClaudeGrant(t *testing.T) {
	const organization = "0a1b2c3d-0000-4000-8000-000000000001"
	start := time.Now().UTC().Truncate(time.Second)
	expiry := start.Add(4 * time.Minute)
	left := "1"
	h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		switch {
		case call.target == claudeProfileURL:
			return http.StatusOK, `{"organization":{"uuid":"` + organization + `"}}`, nil
		case call.method == http.MethodPost:
			left = "0"
			return http.StatusOK, `{"result":"reset"}`, nil
		default:
			return http.StatusOK, `{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":0,"resets_at":"2100-01-01T00:00:00Z"},
				"cedar_ember":{"eligible":true,"at_limit":true,"grants":[{"id":"grant_1","resets_total":1,"resets_left":` + left + `,"ends_at":"` + expiry.Format(time.RFC3339) + `"}]}}`, nil
		}
	}, claudeLogin("claude-a", nil))
	h.tickAt(start)
	calls := h.tickAt(start.Add(15 * time.Second))
	if len(calls) != 3 || calls[0].target != claudeProfileURL || calls[1].target != claudeAPIURL+"/api/organizations/"+organization+"/reset_rate_limits" || calls[2].target != claudeResetsURL {
		t.Fatalf("calls = %+v", calls)
	}
	if body := calls[1].body; ojson.Get(body, "program").String() != "cedar_ember" || ojson.Get(body, "grant_id").String() != "grant_1" || ojson.Get(body, "request_id").String() == "" {
		t.Fatalf("claim body = %s", body)
	}
	if got := calls[1].header.Get("Anthropic-Beta"); got != "oauth-2025-04-20" {
		t.Fatalf("Anthropic-Beta = %q", got)
	}
	auth, _ := h.manager.GetByID("claude-a")
	if windows := coreauth.QuotaWindowsForAuth(auth); len(windows) == 0 || windows[0].UsedPercent == nil || *windows[0].UsedPercent != 0 {
		t.Fatalf("quota windows after the use = %+v", windows)
	}
	if calls = h.tickAt(start.Add(2 * time.Minute)); len(calls) != 0 {
		t.Fatalf("calls after the use = %+v", calls)
	}
}

func TestBankedResetsSkipTheProfileForStoredOrganization(t *testing.T) {
	const organization = "0a1b2c3d-0000-4000-8000-000000000002"
	start := time.Now().UTC().Truncate(time.Second)
	h := newBankedResetHarness(t, &config.Config{}, func(call bankedResetCall) (int, string, error) {
		if call.method == http.MethodPost {
			return http.StatusOK, `{"result":"not_limited"}`, nil
		}
		return http.StatusOK, `{"cedar_ember":{"eligible":true,"grants":[{"id":"grant_1","resets_left":1,"ends_at":"` + start.Add(time.Minute).Format(time.RFC3339) + `"}]}}`, nil
	}, claudeLogin("claude-a", map[string]any{"organization_uuid": organization}))
	h.tickAt(start)
	calls := h.tickAt(start.Add(15 * time.Second))
	if len(calls) != 1 || !strings.Contains(calls[0].target, organization) {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestBankedResetsAutoUseCanBeTurnedOff(t *testing.T) {
	off := false
	cfg := &config.Config{Routing: config.RoutingConfig{AutoUseExpiringResets: &off}}
	start := time.Now().UTC().Truncate(time.Second)
	h := newBankedResetHarness(t, cfg, func(bankedResetCall) (int, string, error) {
		return http.StatusOK, codexCredits(start.Add(time.Minute)), nil
	}, codexLogin("codex-a"))
	h.tickAt(start)
	if posts := postCalls(h.tickAt(start.Add(15 * time.Second))); len(posts) != 0 {
		t.Fatalf("reset was used although the setting is off: %+v", posts)
	}
	if h.manager.BankedResets("codex-a") == nil {
		t.Fatal("resets are no longer read when automatic use is off")
	}
}

func TestBankedResetsReadSchedule(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	status, body := http.StatusOK, codexCredits(start.Add(48*time.Hour))
	h := newBankedResetHarness(t, &config.Config{}, func(bankedResetCall) (int, string, error) { return status, body, nil }, codexLogin("codex-a"))
	reads := func(at time.Duration) int { return len(h.tickAt(start.Add(at))) }

	if got := reads(0); got != 1 {
		t.Fatalf("reads at start = %d", got)
	}
	if got := reads(29 * time.Minute); got != 0 {
		t.Fatalf("reads within the interval = %d", got)
	}
	status, body = http.StatusBadGateway, ""
	if got := reads(30 * time.Minute); got != 1 {
		t.Fatalf("reads after the interval = %d", got)
	}
	if h.manager.BankedResets("codex-a") == nil {
		t.Fatal("a failed read dropped the last known resets")
	}
	if got := reads(34 * time.Minute); got != 0 {
		t.Fatalf("reads before the retry = %d", got)
	}
	status = http.StatusForbidden
	if got := reads(35 * time.Minute); got != 1 {
		t.Fatalf("reads at the retry = %d", got)
	}
	if got := reads(64 * time.Minute); got != 0 {
		t.Fatalf("reads after a denied request = %d", got)
	}
	// A reset the user spent in the panel invalidates the list right away, even
	// though the last read was denied.
	reads(65 * time.Minute)
	h.manager.InvalidateBankedResets("codex-a", h.now.Add(time.Second))
	if got := reads(65*time.Minute + 15*time.Second); got != 1 {
		t.Fatalf("reads after an invalidation = %d", got)
	}
	if got := reads(65*time.Minute + 30*time.Second); got != 0 {
		t.Fatalf("reads after the read for the invalidation was denied = %d", got)
	}
}

func TestBankedResetEligible(t *testing.T) {
	disabled := codexLogin("disabled")
	disabled.Disabled = true
	gateway := codexLogin("gateway")
	gateway.Attributes = map[string]string{"base_url": "https://gateway.example"}
	apiKey := &coreauth.Auth{ID: "key", Provider: "claude", Attributes: map[string]string{"api_key": "k"}, Metadata: map[string]any{"access_token": "t"}}
	other := codexLogin("other")
	other.Provider = "gemini"
	for name, tc := range map[string]struct {
		auth *coreauth.Auth
		want bool
	}{
		"codex login":     {codexLogin("a"), true},
		"claude login":    {claudeLogin("b", nil), true},
		"disabled":        {disabled, false},
		"custom base url": {gateway, false},
		"api key":         {apiKey, false},
		"no token":        {&coreauth.Auth{ID: "c", Provider: "codex"}, false},
		"other provider":  {other, false},
	} {
		if got := bankedResetEligible(tc.auth); got != tc.want {
			t.Errorf("%s: eligible = %v, want %v", name, got, tc.want)
		}
	}
}

func TestBankedResetsStopCancelsRequests(t *testing.T) {
	started := make(chan struct{}, 1)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(blockingBankedResetExecutor{bankedResetUpstream: &bankedResetUpstream{provider: "codex"}, started: started})
	if _, errRegister := manager.Register(coreauth.WithSkipPersist(context.Background()), codexLogin("codex-a")); errRegister != nil {
		t.Fatalf("Register: %v", errRegister)
	}
	service := &Service{coreManager: manager, cfg: &config.Config{}}
	service.startBankedResets(context.Background())
	<-started
	service.stopBankedResets()
	service.stopBankedResets()
}

type blockingBankedResetExecutor struct {
	*bankedResetUpstream
	started chan struct{}
}

func (e blockingBankedResetExecutor) HttpRequest(ctx context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	e.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}
