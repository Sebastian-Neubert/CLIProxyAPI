package cliproxy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	bankedResetInterval = 15 * time.Second
	// bankedResetReadInterval is how often the saved resets of a credential are read.
	bankedResetReadInterval = 30 * time.Minute
	// bankedResetReadRetry spaces reads after a transient failure.
	bankedResetReadRetry = 5 * time.Minute
	// bankedResetUseLead is how long before its expiry a reset is used.
	bankedResetUseLead = 5 * time.Minute
	// bankedResetUseRetry spaces attempts to use the same reset.
	bankedResetUseRetry = time.Minute
	// bankedResetMaxBody bounds the upstream responses kept in memory.
	bankedResetMaxBody = 1 << 20

	codexResetCreditsURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	codexUsageURL        = "https://chatgpt.com/backend-api/wham/usage"
	claudeAPIURL         = "https://api.anthropic.com"
	claudeResetProgram   = "cedar_ember"
	claudeResetsURL      = claudeAPIURL + "/api/oauth/usage?cedar_ember=1&skip_spend=1"
	claudeProfileURL     = claudeAPIURL + "/api/oauth/profile"
)

// errBankedResetDenied marks an answer that a quick retry will not change, such
// as a login without the required scope.
var errBankedResetDenied = errors.New("upstream denied the request")

var errBankedResetAccountReplaced = errors.New("another account took the place of the credential")

// bankedResetPlan tracks the background work of one credential.
type bankedResetPlan struct {
	account string

	reading bool
	// readAt is when the last read started, nextRead when a failed one may be
	// repeated.
	readAt   time.Time
	nextRead time.Time

	using bool
	// uses tracks the attempts per reset until it expires, so that a refused
	// reset does not hold up another one that expires at the same time.
	uses map[bankedResetKey]bankedResetUse
}

// bankedResetKey identifies one use of a reset across reads.
type bankedResetKey struct {
	id        string
	expiresAt int64
	left      int64
}

func keyOfBankedReset(reset coreauth.BankedReset) bankedResetKey {
	return bankedResetKey{id: reset.ID, expiresAt: reset.ExpiresAt.Unix(), left: reset.Left}
}

type bankedResetUse struct {
	attempt int
	next    time.Time
}

// bankedResetKeeper reads the manual resets that Claude and Codex
// subscriptions have saved up, and uses a reset shortly before it expires.
type bankedResetKeeper struct {
	manager *coreauth.Manager
	config  func() *config.Config
	now     func() time.Time

	mu    sync.Mutex
	plans map[string]*bankedResetPlan
	wg    sync.WaitGroup

	stopOnce sync.Once
	cancel   context.CancelFunc
	done     chan struct{}
}

func newBankedResetKeeper(manager *coreauth.Manager, currentConfig func() *config.Config) *bankedResetKeeper {
	return &bankedResetKeeper{
		manager: manager,
		config:  currentConfig,
		now:     time.Now,
		plans:   make(map[string]*bankedResetPlan),
	}
}

// bankedResetEligible limits the loop to subscription logins that talk to the
// official upstream: API keys have no saved resets.
func bankedResetEligible(auth *coreauth.Auth) bool {
	if auth == nil || auth.ID == "" || auth.Disabled || auth.AuthKind() == coreauth.AuthKindAPIKey {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "claude", "codex":
	default:
		return false
	}
	if strings.TrimSpace(auth.Attributes["api_key"]) != "" || strings.TrimSpace(auth.Attributes["base_url"]) != "" {
		return false
	}
	token, _ := auth.Metadata["access_token"].(string)
	return strings.TrimSpace(token) != ""
}

// bankedResetAccount names the account behind a login. The credential ID does
// not: it is a file name, and an upload can put another account there.
func bankedResetAccount(auth *coreauth.Auth) string {
	var account []string
	for _, key := range []string{"account_id", "account_uuid", "organization_uuid", "email"} {
		value, _ := auth.Metadata[key].(string)
		account = append(account, strings.TrimSpace(value))
	}
	identity := strings.Join(account, "|")
	if strings.Trim(identity, "|") == "" {
		// Imported logins may not name their account. New tokens and a new
		// registration then count as a new one, which costs an extra read.
		identity = fmt.Sprintf("%d/%d", auth.RegistrationEpoch, auth.CredentialVersion)
	}
	return strings.ToLower(auth.Provider) + "|" + identity
}

// replaced reports whether the credential is gone or now belongs to another
// account than auth, the login a request was made with.
func (k *bankedResetKeeper) replaced(auth *coreauth.Auth) bool {
	current, ok := k.manager.GetByID(auth.ID)
	return !ok || bankedResetAccount(current) != bankedResetAccount(auth)
}

// tick starts the due reads and uses of every credential in background
// goroutines bound to ctx.
func (k *bankedResetKeeper) tick(ctx context.Context) {
	if k == nil || k.manager == nil || k.manager.HomeEnabled() {
		return
	}
	now := k.now()
	autoUse := k.config().ExpiringResetsAutoUsed()
	auths := k.manager.List()
	known := make(map[string]struct{}, len(auths))
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		known[auth.ID] = struct{}{}
		if !bankedResetEligible(auth) {
			continue
		}
		plan, account := k.plans[auth.ID], bankedResetAccount(auth)
		if plan != nil && plan.account != account {
			k.manager.InvalidateBankedResets(auth.ID, now)
			plan = nil
		}
		if plan == nil {
			plan = &bankedResetPlan{account: account, uses: make(map[bankedResetKey]bankedResetUse)}
			k.plans[auth.ID] = plan
		}
		snapshot := k.manager.BankedResets(auth.ID)
		// An invalidation asks for a new read, even while a failed one from
		// before it holds back the next try.
		allowed := !now.Before(plan.nextRead) || k.manager.BankedResetsInvalidatedAt(auth.ID).After(plan.readAt)
		if !plan.reading && allowed && snapshot.NeedsRead(now, bankedResetReadInterval) {
			plan.reading = true
			plan.readAt = now
			k.wg.Add(1)
			go k.read(ctx, auth, plan)
		}
		if !autoUse || plan.using {
			continue
		}
		due := slices.DeleteFunc(snapshot.ExpiringWithin(now, bankedResetUseLead), func(reset coreauth.BankedReset) bool {
			return now.Before(plan.uses[keyOfBankedReset(reset)].next)
		})
		if len(due) == 0 {
			continue
		}
		// The first to expire goes first. Resets that expire together take
		// turns, so that refusals of some do not leave another one untried.
		reset := slices.MinFunc(due, func(a, b coreauth.BankedReset) int {
			return cmp.Or(
				a.ExpiresAt.Compare(b.ExpiresAt),
				plan.uses[keyOfBankedReset(a)].next.Compare(plan.uses[keyOfBankedReset(b)].next),
			)
		})
		plan.using = true
		k.wg.Add(1)
		go k.use(ctx, auth, reset, plan, plan.uses[keyOfBankedReset(reset)].attempt)
	}
	isKnown := func(authID string) bool {
		_, ok := known[authID]
		return ok
	}
	for id, plan := range k.plans {
		maps.DeleteFunc(plan.uses, func(key bankedResetKey, _ bankedResetUse) bool { return key.expiresAt < now.Unix() })
		if !isKnown(id) && !plan.reading && !plan.using {
			delete(k.plans, id)
		}
	}
	k.manager.RetainBankedResets(isKnown)
}

func (k *bankedResetKeeper) read(ctx context.Context, auth *coreauth.Auth, plan *bankedResetPlan) {
	defer k.wg.Done()
	_, errRead := k.readResets(ctx, auth)
	k.mu.Lock()
	defer k.mu.Unlock()
	plan.reading = false
	if errRead == nil {
		plan.nextRead = time.Time{}
		return
	}
	// The last known list stays in place.
	delay := bankedResetReadRetry
	if errors.Is(errRead, coreauth.ErrNoBankedResets) || errors.Is(errRead, errBankedResetDenied) {
		delay = bankedResetReadInterval
	}
	plan.nextRead = k.now().Add(delay)
	if ctx.Err() == nil {
		log.Debugf("banked resets: reading %s credential %s failed, next try in %s: %v", auth.Provider, auth.ID, delay, errRead)
	}
}

// readResets fetches and stores the resets of one credential. It returns the
// response body, which for Claude also carries the current usage.
func (k *bankedResetKeeper) readResets(ctx context.Context, auth *coreauth.Auth) ([]byte, error) {
	startedAt := k.now()
	target := codexResetCreditsURL
	if strings.EqualFold(auth.Provider, "claude") {
		target = claudeResetsURL
	}
	body, errRequest := k.request(ctx, auth, http.MethodGet, target, nil)
	if errRequest != nil {
		return nil, errRequest
	}
	snapshot, errParse := coreauth.ParseBankedResets(auth.Provider, body, startedAt)
	if errParse != nil {
		return nil, errParse
	}
	if k.replaced(auth) {
		return nil, errBankedResetAccountReplaced
	}
	k.manager.SetBankedResets(auth.ID, snapshot)
	return body, nil
}

// use spends one expiring reset and then refreshes what the proxy knows about
// the credential.
func (k *bankedResetKeeper) use(ctx context.Context, auth *coreauth.Auth, reset coreauth.BankedReset, plan *bankedResetPlan, attempt int) {
	defer k.wg.Done()
	outcome, errUse := k.spend(ctx, auth, reset, attempt)
	switch {
	case errUse != nil:
		if ctx.Err() == nil {
			log.Warnf("banked resets: using a reset of %s credential %s that expires at %s failed: %v", auth.Provider, auth.ID, reset.ExpiresAt.UTC().Format(time.RFC3339), errUse)
		}
	case outcome.used:
		log.Infof("banked resets: used the reset of %s credential %s that expires at %s: %s", auth.Provider, auth.ID, reset.ExpiresAt.UTC().Format(time.RFC3339), outcome.code)
		if k.replaced(auth) {
			break
		}
		if _, _, errReset := k.manager.ResetQuota(ctx, auth.ID); errReset != nil {
			log.Warnf("banked resets: clearing the cooldown of %s credential %s failed: %v", auth.Provider, auth.ID, errReset)
		}
		k.manager.InvalidateBankedResets(auth.ID, k.now())
		if errRefresh := k.refreshAfterUse(ctx, auth); errRefresh != nil && ctx.Err() == nil {
			log.Debugf("banked resets: refreshing %s credential %s failed: %v", auth.Provider, auth.ID, errRefresh)
		}
	default:
		log.Infof("banked resets: %s credential %s did not take the reset that expires at %s: %s", auth.Provider, auth.ID, reset.ExpiresAt.UTC().Format(time.RFC3339), outcome.code)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	plan.using = false
	// A definite refusal spent nothing, so the next attempt is a new request.
	// After an unknown outcome the same request ID keeps upstream from
	// spending twice.
	if errUse == nil && !outcome.used {
		attempt++
	}
	plan.uses[keyOfBankedReset(reset)] = bankedResetUse{attempt: attempt, next: k.now().Add(bankedResetUseRetry)}
}

// refreshAfterUse reads the remaining resets and records the usage after the
// reset, which would otherwise only show with the next model request.
func (k *bankedResetKeeper) refreshAfterUse(ctx context.Context, auth *coreauth.Auth) error {
	body, errRead := k.readResets(ctx, auth)
	if strings.EqualFold(auth.Provider, "codex") {
		body, errRead = k.request(ctx, auth, http.MethodGet, codexUsageURL, nil)
	}
	if errRead != nil {
		return errRead
	}
	observation, ok := coreauth.QuotaObservationFromUsage(auth.Provider, body, k.now())
	if !ok {
		return errors.New("usage response has no quota window")
	}
	if k.replaced(auth) {
		return errBankedResetAccountReplaced
	}
	k.manager.RestoreQuotaObservation(auth.ID, observation)
	return nil
}

// bankedResetOutcome is a definite upstream answer to using a reset.
type bankedResetOutcome struct {
	code string
	// used means the reset is spent, now or by an earlier attempt whose answer
	// got lost.
	used bool
}

func (k *bankedResetKeeper) spend(ctx context.Context, auth *coreauth.Auth, reset coreauth.BankedReset, attempt int) (bankedResetOutcome, error) {
	if strings.EqualFold(auth.Provider, "claude") {
		return k.spendClaude(ctx, auth, reset, attempt)
	}
	return k.spendCodex(ctx, auth, reset, attempt)
}

func (k *bankedResetKeeper) spendCodex(ctx context.Context, auth *coreauth.Auth, reset coreauth.BankedReset, attempt int) (bankedResetOutcome, error) {
	accountID, _ := auth.Metadata["account_id"].(string)
	payload, errMarshal := json.Marshal(map[string]string{
		"credit_id":         reset.ID,
		"redeem_request_id": bankedResetRequestID("codex", accountID, reset, attempt),
	})
	if errMarshal != nil {
		return bankedResetOutcome{}, fmt.Errorf("build request: %w", errMarshal)
	}
	body, errRequest := k.request(ctx, auth, http.MethodPost, codexResetCreditsURL+"/consume", payload)
	if errRequest != nil {
		return bankedResetOutcome{}, errRequest
	}
	switch code := ojson.GetBytes(body, "code").String(); code {
	case "reset", "already_redeemed":
		return bankedResetOutcome{code: code, used: true}, nil
	case "nothing_to_reset", "no_credit":
		return bankedResetOutcome{code: code}, nil
	default:
		return bankedResetOutcome{}, errors.New("upstream gave an unknown answer")
	}
}

func (k *bankedResetKeeper) spendClaude(ctx context.Context, auth *coreauth.Auth, reset coreauth.BankedReset, attempt int) (bankedResetOutcome, error) {
	organization, errOrganization := k.claudeOrganization(ctx, auth)
	if errOrganization != nil {
		return bankedResetOutcome{}, fmt.Errorf("read organization: %w", errOrganization)
	}
	payload, errMarshal := json.Marshal(map[string]string{
		"program":    claudeResetProgram,
		"grant_id":   reset.ID,
		"request_id": bankedResetRequestID("claude", organization, reset, attempt),
	})
	if errMarshal != nil {
		return bankedResetOutcome{}, fmt.Errorf("build request: %w", errMarshal)
	}
	body, errRequest := k.request(ctx, auth, http.MethodPost, claudeAPIURL+"/api/organizations/"+organization+"/reset_rate_limits", payload)
	if errRequest != nil {
		return bankedResetOutcome{}, errRequest
	}
	switch result := ojson.GetBytes(body, "result").String(); result {
	case "reset", "already_used":
		return bankedResetOutcome{code: result, used: true}, nil
	case "not_limited", "cooldown", "ineligible", "unavailable":
		return bankedResetOutcome{code: result}, nil
	default:
		return bankedResetOutcome{}, errors.New("upstream gave an unknown answer")
	}
}

// claudeOrganization returns the organization a reset is claimed for. Logins
// made through the proxy store it, imported ones need a profile request.
func (k *bankedResetKeeper) claudeOrganization(ctx context.Context, auth *coreauth.Auth) (string, error) {
	stored, _ := auth.Metadata["organization_uuid"].(string)
	if parsed, errParse := uuid.Parse(strings.TrimSpace(stored)); errParse == nil {
		return parsed.String(), nil
	}
	body, errRequest := k.request(ctx, auth, http.MethodGet, claudeProfileURL, nil)
	if errRequest != nil {
		return "", errRequest
	}
	parsed, errParse := uuid.Parse(ojson.GetBytes(body, "organization.uuid").String())
	if errParse != nil {
		return "", errors.New("profile has no organization")
	}
	return parsed.String(), nil
}

// bankedResetRequestID derives the idempotency key of one attempt. Being
// derived, it survives a restart and is the same for two logins of an account.
func bankedResetRequestID(provider, account string, reset coreauth.BankedReset, attempt int) string {
	name := fmt.Sprintf("cliproxy-banked-reset|%s|%s|%s|%d|%d|%d", provider, account, reset.ID, reset.ExpiresAt.Unix(), reset.Left, attempt)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

// request sends one account request with the credential's token and proxy.
func (k *bankedResetKeeper) request(ctx context.Context, auth *coreauth.Auth, method, target string, payload []byte) ([]byte, error) {
	var requestBody io.Reader
	if payload != nil {
		requestBody = bytes.NewReader(payload)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, target, requestBody)
	if errRequest != nil {
		return nil, fmt.Errorf("create request: %w", errRequest)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if strings.EqualFold(auth.Provider, "claude") {
		req.Header.Set("User-Agent", "claude-cli/"+helps.DefaultClaudeVersion(k.config())+" (external, cli)")
		req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	} else {
		// The Codex User-Agent also selects the ChatGPT login over a nested
		// SIWC token, which the account endpoints do not accept.
		req.Header.Set("User-Agent", helps.CodexDefaultUserAgent)
		req.Header.Set("Originator", "Codex Desktop")
		req.Header.Set("OpenAI-Beta", "codex-1")
		if accountID, _ := auth.Metadata["account_id"].(string); strings.TrimSpace(accountID) != "" {
			req.Header.Set("Chatgpt-Account-Id", strings.TrimSpace(accountID))
		}
	}
	resp, errDo := k.manager.HttpRequest(ctx, auth, req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("banked resets: close response body error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, bankedResetMaxBody))
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w with status %d", errBankedResetDenied, resp.StatusCode)
	case resp.StatusCode < http.StatusOK, resp.StatusCode >= http.StatusMultipleChoices:
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	if errRead != nil {
		return nil, fmt.Errorf("read response: %w", errRead)
	}
	return body, nil
}

func (k *bankedResetKeeper) start(ctx context.Context) {
	if k == nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	k.cancel = cancel
	k.done = make(chan struct{})
	go func() {
		defer close(k.done)
		ticker := time.NewTicker(bankedResetInterval)
		defer ticker.Stop()
		for {
			k.tick(loopCtx)
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// stop ends the loop and cancels in-flight requests.
func (k *bankedResetKeeper) stop() {
	if k == nil {
		return
	}
	k.stopOnce.Do(func() {
		if k.cancel != nil {
			k.cancel()
			<-k.done
		}
		k.wg.Wait()
	})
}

// startBankedResets launches the loop. The config is read on every tick, so
// changing routing.auto-use-expiring-resets does not need a restart.
func (s *Service) startBankedResets(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	keeper := newBankedResetKeeper(s.coreManager, s.currentConfig)
	keeper.start(ctx)
	s.bankedResets = keeper
}

func (s *Service) stopBankedResets() {
	if s == nil || s.bankedResets == nil {
		return
	}
	s.bankedResets.stop()
}
