package cliproxy

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// codexModelDiscoveryInterval is how often each ChatGPT login's model list is polled.
const codexModelDiscoveryInterval = 30 * time.Minute

// codexModelDiscoveryOriginator matches the originator sent on Codex OAuth requests.
const codexModelDiscoveryOriginator = "codex-tui"

// codexModelDiscovery keeps the models the ChatGPT Codex backend lists for each
// login, so models released after the static catalog was published still reach
// clients. Catalog entries always win; discovery only adds missing models.
type codexModelDiscovery struct {
	mu     sync.Mutex
	byAuth map[string][]map[string]any
}

// entries returns the listed live model entries last fetched for authID.
func (d *codexModelDiscovery) entries(authID string) []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.byAuth[authID]
}

// set stores entries for authID and reports whether they changed.
func (d *codexModelDiscovery) set(authID string, entries []map[string]any) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byAuth == nil {
		d.byAuth = make(map[string][]map[string]any)
	}
	if reflect.DeepEqual(d.byAuth[authID], entries) {
		return false
	}
	d.byAuth[authID] = entries
	return true
}

// retain drops logins that no longer exist and returns the union of the
// remaining entries for publication as Codex app templates.
func (d *codexModelDiscovery) retain(authIDs map[string]struct{}) []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	var union []map[string]any
	seen := make(map[string]struct{})
	for authID, entries := range d.byAuth {
		if _, ok := authIDs[authID]; !ok {
			delete(d.byAuth, authID)
			continue
		}
		for _, entry := range entries {
			slug, _ := entry["slug"].(string)
			if _, dup := seen[slug]; dup {
				continue
			}
			seen[slug] = struct{}{}
			union = append(union, entry)
		}
	}
	return union
}

// codexDiscoveryHook wakes discovery when a Codex login is added.
type codexDiscoveryHook struct {
	coreauth.NoopHook
	wake chan struct{}
}

func (h codexDiscoveryHook) OnAuthRegistered(_ context.Context, auth *coreauth.Auth) {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (s *Service) runCodexModelDiscovery(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	wake := make(chan struct{}, 1)
	removeHook := s.coreManager.AddHook(codexDiscoveryHook{wake: wake})
	defer removeHook()

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
		}
		s.refreshCodexDiscoveredModels(ctx)
		timer.Reset(codexModelDiscoveryInterval)
	}
}

// refreshCodexDiscoveredModels polls every ChatGPT login once and re-registers
// the logins whose live model list changed. Failed polls keep the last list.
func (s *Service) refreshCodexDiscoveredModels(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	clientVersion := registry.CodexDiscoveryClientVersion()
	present := make(map[string]struct{})
	var changed []*coreauth.Auth
	for _, item := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if !codexDiscoveryEligible(item) {
			continue
		}
		present[item.ID] = struct{}{}
		entries, errFetch := s.fetchCodexClientModels(ctx, item, clientVersion)
		if errFetch != nil {
			log.Debugf("codex model discovery: auth %s: %v", item.ID, errFetch)
			continue
		}
		if s.codexDiscovery.set(item.ID, entries) {
			changed = append(changed, item)
		}
	}
	registry.SetCodexDiscoveredClientModels(s.codexDiscovery.retain(present))

	for _, item := range changed {
		if ctx.Err() != nil {
			return
		}
		latest, ok := s.coreManager.GetByID(item.ID)
		if !ok || latest == nil || latest.Disabled {
			continue
		}
		s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil)
		if added := s.codexDiscoveredAdditions(latest); len(added) > 0 {
			log.Infof("codex model discovery: auth %s now offers %s", latest.ID, strings.Join(added, ", "))
		}
	}
}

func codexDiscoveryEligible(auth *coreauth.Auth) bool {
	if auth == nil || auth.ID == "" || auth.Disabled {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey || coreauth.IsCodexUseSIWC(auth) {
		return false
	}
	token, _ := auth.Metadata["access_token"].(string)
	return strings.TrimSpace(token) != ""
}

func (s *Service) fetchCodexClientModels(ctx context.Context, auth *coreauth.Auth, clientVersion string) ([]map[string]any, error) {
	cfg := s.currentConfig()
	token, _ := auth.Metadata["access_token"].(string)
	accountID, _ := auth.Metadata["account_id"].(string)
	baseURL := ""
	if auth.Attributes != nil {
		baseURL = auth.Attributes["base_url"]
	}
	userAgent := helps.CodexDefaultUserAgent
	if cfg != nil {
		if configured := strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent); configured != "" {
			userAgent = configured
		}
	}
	fetchCtx := s.coreManager.WithAuthTransport(ctx, auth)
	client := helps.NewProxyAwareHTTPClient(fetchCtx, cfg, auth, 0)
	entries, errFetch := codexauth.FetchClientModels(fetchCtx, client, codexauth.ClientModelsRequest{
		BaseURL:       baseURL,
		AccessToken:   token,
		AccountID:     accountID,
		ClientVersion: clientVersion,
		UserAgent:     userAgent,
		Originator:    codexModelDiscoveryOriginator,
	})
	if errFetch != nil {
		return nil, errFetch
	}
	listed := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if registry.CodexClientModelListed(entry) {
			listed = append(listed, entry)
		}
	}
	return listed, nil
}

// withCodexDiscoveredModels appends the live models of authID that its catalog
// plan list lacks. Known catalog entries are reused; unknown ones are built from
// the live entry on top of the newest catalog model of the same family.
func (s *Service) withCodexDiscoveredModels(authID string, models []*ModelInfo) []*ModelInfo {
	if s == nil {
		return models
	}
	entries := s.codexDiscovery.entries(authID)
	if len(entries) == 0 {
		return models
	}
	known := make(map[string]struct{}, len(models)+len(entries))
	for _, model := range models {
		if model != nil {
			known[strings.ToLower(model.ID)] = struct{}{}
		}
	}
	merged := slices.Clone(models)
	for _, entry := range entries {
		slug, _ := entry["slug"].(string)
		key := strings.ToLower(strings.TrimSpace(slug))
		if key == "" {
			continue
		}
		if _, ok := known[key]; ok {
			continue
		}
		info := registry.LookupStaticModelInfoByChannel(slug, "codex")
		if info == nil {
			info = registry.CodexModelInfoFromClientModel(entry, codexDiscoveryBaseModel(models, slug))
		}
		if info == nil {
			continue
		}
		known[key] = struct{}{}
		merged = append(merged, info)
	}
	return merged
}

// codexDiscoveredAdditions lists the live models of auth that its catalog plan
// list does not contain, for logging.
func (s *Service) codexDiscoveredAdditions(auth *coreauth.Auth) []string {
	planModels := codexPlanModels(auth)
	merged := s.withCodexDiscoveredModels(auth.ID, planModels)
	added := make([]string, 0, len(merged)-len(planModels))
	for _, model := range merged[len(planModels):] {
		added = append(added, model.ID)
	}
	return added
}

// codexPlanModels returns the catalog models for a ChatGPT login's plan.
func codexPlanModels(auth *coreauth.Auth) []*ModelInfo {
	planType := ""
	if auth != nil && auth.Attributes != nil {
		planType = strings.TrimSpace(auth.Attributes["plan_type"])
	}
	switch strings.ToLower(planType) {
	case "plus":
		return registry.GetCodexPlusModels()
	case "team", "business", "go":
		return registry.GetCodexTeamModels()
	case "free":
		return registry.GetCodexFreeModels()
	default:
		return registry.GetCodexProModels()
	}
}

// codexDiscoveryBaseModel returns the newest catalog model of the same family
// as slug (for example "gpt-6.2-astra" for "gpt-6.3-astra"), or nil.
func codexDiscoveryBaseModel(models []*ModelInfo, slug string) *ModelInfo {
	family := registry.CodexModelFamily(slug)
	if family == "" {
		return nil
	}
	var base *ModelInfo
	for _, model := range models {
		if model == nil || registry.CodexModelFamily(model.ID) != family {
			continue
		}
		if base == nil || model.Created > base.Created {
			base = model
		}
	}
	return base
}
