package registry

import (
	"slices"
	"testing"
)

func codexDiscoveredTestEntry() map[string]any {
	return map[string]any{
		"slug":           "gpt-99.1-astra",
		"display_name":   "GPT-99.1-Astra",
		"description":    "Newest model.",
		"visibility":     "list",
		"context_window": float64(300000),
		"input_modalities": []any{
			"text", "image", "audio",
		},
		"supported_reasoning_levels": []any{
			map[string]any{"effort": "low"},
			map[string]any{"effort": "max"},
			map[string]any{"effort": "ultra"},
			map[string]any{"effort": "persistent"},
		},
	}
}

func TestCodexModelInfoFromClientModelInheritsFamilyBase(t *testing.T) {
	webSearch := true
	base := &ModelInfo{
		ID: "gpt-99.0-astra", Object: "model", OwnedBy: "openai", Type: "openai",
		DisplayName: "GPT 99.0 Astra", Description: "Old.", ContextLength: 272000,
		MaxCompletionTokens: 128000, SupportedParameters: []string{"tools"},
		SupportedOutputModalities:  []string{"text"},
		NativeCapabilities:         &NativeCapabilities{WebSearch: &webSearch},
		SupportConfigurationUpdate: true, SupportsDecisions: true,
		Thinking: &ThinkingSupport{Levels: []string{"low", "high"}},
	}

	info := CodexModelInfoFromClientModel(codexDiscoveredTestEntry(), base)
	if info == nil {
		t.Fatal("expected a model info")
	}
	if info.ID != "gpt-99.1-astra" || info.Version != "gpt-99.1" || info.DisplayName != "GPT-99.1-Astra" || info.Description != "Newest model." {
		t.Fatalf("identity = %+v", info)
	}
	if info.ContextLength != 300000 || info.MaxCompletionTokens != 128000 {
		t.Fatalf("limits = context %d, max tokens %d", info.ContextLength, info.MaxCompletionTokens)
	}
	if info.Thinking == nil || !slices.Equal(info.Thinking.Levels, []string{"low", "max"}) {
		t.Fatalf("thinking = %+v, want only levels the pipeline accepts", info.Thinking)
	}
	if !slices.Equal(info.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("input modalities = %v", info.SupportedInputModalities)
	}
	if info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || !*info.NativeCapabilities.WebSearch {
		t.Fatal("expected native web search inherited from the family base")
	}
	if !info.SupportConfigurationUpdate || info.SupportsDecisions {
		t.Fatalf("configuration update = %v, decisions = %v", info.SupportConfigurationUpdate, info.SupportsDecisions)
	}
	if base.ID != "gpt-99.0-astra" || !slices.Equal(base.Thinking.Levels, []string{"low", "high"}) {
		t.Fatal("base model was modified")
	}
}

func TestCodexModelInfoFromClientModelWithoutBase(t *testing.T) {
	entry := codexDiscoveredTestEntry()
	entry["input_modalities"] = []any{"text"}
	entry["supported_reasoning_levels"] = []any{map[string]any{"effort": "ultra"}}

	info := CodexModelInfoFromClientModel(entry, nil)
	if info == nil || info.OwnedBy != "openai" || info.Type != "openai" || info.Object != "model" {
		t.Fatalf("info = %+v", info)
	}
	if info.Thinking != nil {
		t.Fatalf("thinking = %+v, want nil without accepted levels", info.Thinking)
	}
	if !slices.Equal(info.SupportedInputModalities, []string{"text"}) || !slices.Equal(info.SupportedParameters, []string{"tools"}) {
		t.Fatalf("defaults = %+v", info)
	}
	if CodexModelInfoFromClientModel(map[string]any{}, nil) != nil {
		t.Fatal("expected nil for an entry without slug")
	}
}

func TestCodexModelFamily(t *testing.T) {
	for slug, want := range map[string]string{
		"gpt-6.3-astra":     "astra",
		"GPT-6-Luna":        "luna",
		"gpt-5.5":           "",
		"gpt-6":             "",
		"codex-auto-review": "review",
		"astra":             "",
		"gpt-6.3-":          "",
	} {
		if got := CodexModelFamily(slug); got != want {
			t.Errorf("CodexModelFamily(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestCodexDiscoveryClientVersionUsesNewestObservedClient(t *testing.T) {
	codexDiscovered.mu.Lock()
	previous := codexDiscovered.clientVersion
	codexDiscovered.clientVersion = ""
	codexDiscovered.mu.Unlock()
	t.Cleanup(func() {
		codexDiscovered.mu.Lock()
		codexDiscovered.clientVersion = previous
		codexDiscovered.mu.Unlock()
	})

	if got := CodexDiscoveryClientVersion(); got != DefaultCodexDiscoveryClientVersion {
		t.Fatalf("default = %q", got)
	}
	ObserveCodexClientVersion("0.100.0")
	ObserveCodexClientVersion("cpa")
	ObserveCodexClientVersion("")
	if got := CodexDiscoveryClientVersion(); got != DefaultCodexDiscoveryClientVersion {
		t.Fatalf("older or invalid versions changed the result to %q", got)
	}
	ObserveCodexClientVersion("0.180.2")
	ObserveCodexClientVersion("0.179.9")
	if got := CodexDiscoveryClientVersion(); got != "0.180.2" {
		t.Fatalf("version = %q, want 0.180.2", got)
	}
	ObserveCodexClientVersion("0.999999999.0")
	ObserveCodexClientVersion("1.0.0.0.0.0")
	if got := CodexDiscoveryClientVersion(); got != "0.180.2" {
		t.Fatalf("oversized or non-triple versions changed the result to %q", got)
	}
	ObserveCodexClientVersion("0.0181.00")
	if got := CodexDiscoveryClientVersion(); got != "0.181.0" {
		t.Fatalf("version = %q, want canonical 0.181.0", got)
	}
}

func TestCodexDiscoveredClientModelsLookup(t *testing.T) {
	t.Cleanup(func() { SetCodexDiscoveredClientModels(nil) })
	SetCodexDiscoveredClientModels([]map[string]any{codexDiscoveredTestEntry(), {"slug": ""}})
	if _, ok := LookupCodexDiscoveredClientModel("gpt-99.1-astra"); !ok {
		t.Fatal("expected discovered entry")
	}
	SetCodexDiscoveredClientModels(nil)
	if _, ok := LookupCodexDiscoveredClientModel("gpt-99.1-astra"); ok {
		t.Fatal("expected entry to be replaced")
	}
}

func TestCodexClientModelListed(t *testing.T) {
	if !CodexClientModelListed(map[string]any{"slug": "a", "visibility": "list"}) {
		t.Fatal("listed entry rejected")
	}
	if CodexClientModelListed(map[string]any{"slug": "a", "visibility": "hide"}) || CodexClientModelListed(map[string]any{"visibility": "list"}) {
		t.Fatal("hidden or slugless entry accepted")
	}
}
