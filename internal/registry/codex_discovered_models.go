package registry

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// DefaultCodexDiscoveryClientVersion is the client_version sent to the Codex
// models endpoint until a real Codex client reports a newer one. The backend
// hides models whose minimal_client_version is above the requested version.
const DefaultCodexDiscoveryClientVersion = "0.177.1"

// codexDiscoveredLevels are the reasoning levels the thinking pipeline accepts.
var codexDiscoveredLevels = map[string]struct{}{
	"minimal": {}, "low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {},
}

var codexDiscovered = struct {
	mu            sync.RWMutex
	clientModels  map[string]map[string]any
	clientVersion string
}{}

// SetCodexDiscoveredClientModels replaces the live Codex model entries used as
// Codex app templates for slugs the static Codex client catalog does not know.
func SetCodexDiscoveredClientModels(entries []map[string]any) {
	models := make(map[string]map[string]any, len(entries))
	for _, entry := range entries {
		slug := codexClientModelSlug(entry)
		if slug == "" {
			continue
		}
		models[slug] = entry
	}
	codexDiscovered.mu.Lock()
	codexDiscovered.clientModels = models
	codexDiscovered.mu.Unlock()
}

// LookupCodexDiscoveredClientModel returns the live Codex app template for slug.
// The returned map is shared; callers must clone it before modifying it.
func LookupCodexDiscoveredClientModel(slug string) (map[string]any, bool) {
	codexDiscovered.mu.RLock()
	defer codexDiscovered.mu.RUnlock()
	entry, ok := codexDiscovered.clientModels[strings.TrimSpace(slug)]
	return entry, ok
}

// ObserveCodexClientVersion records the client_version of a real Codex client
// so discovery can request every model that client is able to use.
func ObserveCodexClientVersion(version string) {
	// Only plain major.minor.patch hints with small parts are kept, stored in
	// canonical form, so one odd caller cannot pin an unusable process-wide value.
	parts := parseCodexVersion(strings.TrimSpace(version))
	if len(parts) != 3 || slices.Max(parts) > 9999 {
		return
	}
	version = fmt.Sprintf("%d.%d.%d", parts[0], parts[1], parts[2])
	codexDiscovered.mu.Lock()
	defer codexDiscovered.mu.Unlock()
	if compareCodexVersions(version, codexDiscovered.clientVersion) > 0 {
		codexDiscovered.clientVersion = version
	}
}

// CodexDiscoveryClientVersion returns the newest observed Codex client version,
// or the default when no newer client has been seen.
func CodexDiscoveryClientVersion() string {
	codexDiscovered.mu.RLock()
	observed := codexDiscovered.clientVersion
	codexDiscovered.mu.RUnlock()
	if compareCodexVersions(observed, DefaultCodexDiscoveryClientVersion) > 0 {
		return observed
	}
	return DefaultCodexDiscoveryClientVersion
}

// CodexClientModelListed reports whether a live entry is meant for the model picker.
func CodexClientModelListed(entry map[string]any) bool {
	if codexClientModelSlug(entry) == "" {
		return false
	}
	visibility, _ := entry["visibility"].(string)
	return strings.EqualFold(strings.TrimSpace(visibility), "list")
}

// CodexModelInfoFromClientModel builds a registry entry for a live Codex model.
// Fields the live entry does not describe (supported parameters, native
// capabilities, output limits) are inherited from base, the closest catalog model.
func CodexModelInfoFromClientModel(entry map[string]any, base *ModelInfo) *ModelInfo {
	slug := codexClientModelSlug(entry)
	if slug == "" {
		return nil
	}
	info := &ModelInfo{Object: "model", OwnedBy: "openai", Type: "openai"}
	if base != nil {
		info = cloneModelInfo(base)
		info.SourceModelID = ""
		info.MetadataModelID = ""
		info.OAuthAlias = ""
		info.OAuthAliasSource = ""
		info.UserDefined = false
		// Decisions support depends on the concrete model; only the catalog may opt in.
		info.SupportsDecisions = false
	}
	info.ID = slug
	info.Version = slug
	if family := CodexModelFamily(slug); family != "" {
		info.Version = strings.TrimSuffix(slug, "-"+family)
	}
	if name, _ := entry["display_name"].(string); strings.TrimSpace(name) != "" {
		info.DisplayName = strings.TrimSpace(name)
	} else {
		info.DisplayName = slug
	}
	if description, _ := entry["description"].(string); strings.TrimSpace(description) != "" {
		info.Description = strings.TrimSpace(description)
	}
	if contextWindow := codexIntValue(entry["context_window"]); contextWindow > 0 {
		info.ContextLength = contextWindow
	}

	info.Thinking = nil
	if levels := codexDiscoveredReasoningLevels(entry); len(levels) > 0 {
		info.Thinking = &ThinkingSupport{Levels: levels}
	}

	modalities := []string{"text"}
	if rawModalities, ok := entry["input_modalities"].([]any); ok {
		for _, raw := range rawModalities {
			if value, _ := raw.(string); strings.EqualFold(strings.TrimSpace(value), "image") {
				modalities = append(modalities, "image")
				break
			}
		}
	}
	info.SupportedInputModalities = modalities
	if len(info.SupportedOutputModalities) == 0 {
		info.SupportedOutputModalities = []string{"text"}
	}
	if len(info.SupportedParameters) == 0 {
		info.SupportedParameters = []string{"tools"}
	}
	return info
}

// CodexModelFamily returns the trailing family name of a Codex slug, such as
// "astra" for "gpt-6.3-astra". Slugs without a non-numeric suffix have none.
func CodexModelFamily(slug string) string {
	slug = strings.ToLower(strings.TrimSpace(slug))
	idx := strings.LastIndex(slug, "-")
	if idx <= 0 || idx == len(slug)-1 {
		return ""
	}
	family := slug[idx+1:]
	if family[0] >= '0' && family[0] <= '9' {
		return ""
	}
	return family
}

func codexDiscoveredReasoningLevels(entry map[string]any) []string {
	rawLevels, _ := entry["supported_reasoning_levels"].([]any)
	levels := make([]string, 0, len(rawLevels))
	seen := make(map[string]struct{}, len(rawLevels))
	for _, raw := range rawLevels {
		levelEntry, _ := raw.(map[string]any)
		effort, _ := levelEntry["effort"].(string)
		effort = strings.ToLower(strings.TrimSpace(effort))
		if _, ok := codexDiscoveredLevels[effort]; !ok {
			continue
		}
		if _, dup := seen[effort]; dup {
			continue
		}
		seen[effort] = struct{}{}
		levels = append(levels, effort)
	}
	return levels
}

func codexClientModelSlug(entry map[string]any) string {
	if entry == nil {
		return ""
	}
	slug, _ := entry["slug"].(string)
	return strings.TrimSpace(slug)
}

func codexIntValue(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case interface{ Int64() (int64, error) }:
		n, err := v.Int64()
		if err == nil {
			return int(n)
		}
	}
	return 0
}

func parseCodexVersion(version string) []int64 {
	if version == "" {
		return nil
	}
	parts := strings.Split(version, ".")
	numbers := make([]int64, 0, len(parts))
	for _, part := range parts {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n < 0 {
			return nil
		}
		numbers = append(numbers, n)
	}
	return numbers
}

// compareCodexVersions compares dotted versions; unparseable versions sort lowest.
func compareCodexVersions(a, b string) int {
	left, right := parseCodexVersion(a), parseCodexVersion(b)
	switch {
	case left == nil && right == nil:
		return 0
	case left == nil:
		return -1
	case right == nil:
		return 1
	}
	for i := 0; i < len(left) || i < len(right); i++ {
		var l, r int64
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		if l != r {
			if l < r {
				return -1
			}
			return 1
		}
	}
	return 0
}
