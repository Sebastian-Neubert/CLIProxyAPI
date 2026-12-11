package models

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCodexClientModelsResponse_UsesDiscoveredTemplateForUncatalogedModel(t *testing.T) {
	const slug = "gpt-99.1-astra"
	t.Cleanup(func() { registry.SetCodexDiscoveredClientModels(nil) })
	registry.SetCodexDiscoveredClientModels([]map[string]any{{
		"slug":                       slug,
		"display_name":               "GPT-99.1-Astra",
		"priority":                   float64(1),
		"visibility":                 "list",
		"base_instructions":          "live instructions",
		"supports_decisions":         true,
		"default_reasoning_level":    "medium",
		"supported_reasoning_levels": []any{map[string]any{"effort": "medium"}, map[string]any{"effort": "persistent"}},
	}})

	resp := BuildResponse([]map[string]any{{"id": "gpt-5.5"}, {"id": slug}}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %v", resp["models"])
	}
	entry := models[0]
	if stringModelValue(entry, "slug") != slug {
		t.Fatalf("first model = %q, want the discovered model sorted by its live priority", stringModelValue(entry, "slug"))
	}
	if got := intModelValue(entry, "priority"); got != 1 {
		t.Fatalf("priority = %d, want live priority 1", got)
	}
	if got := stringModelValue(entry, "base_instructions"); got != "live instructions" {
		t.Fatalf("base_instructions = %q, want the live template", got)
	}
	if _, ok := entry["supports_decisions"]; ok {
		t.Fatal("supports_decisions must be derived from routes, not the live template")
	}
	levels, _ := entry["supported_reasoning_levels"].([]any)
	if len(levels) != 1 {
		t.Fatalf("reasoning levels = %v, want unknown levels dropped", levels)
	}

	discovered, _ := registry.LookupCodexDiscoveredClientModel(slug)
	if _, ok := discovered["supports_decisions"]; !ok {
		t.Fatal("shared discovered template was modified")
	}
}

func TestCodexClientModelsResponse_CatalogTemplateWinsOverDiscovered(t *testing.T) {
	t.Cleanup(func() { registry.SetCodexDiscoveredClientModels(nil) })
	registry.SetCodexDiscoveredClientModels([]map[string]any{{
		"slug": "gpt-5.5", "display_name": "Live GPT-5.5", "base_instructions": "live instructions",
	}})

	resp := BuildResponse([]map[string]any{{"id": "gpt-5.5"}}, nil, false)
	models, _ := resp["models"].([]map[string]any)
	if len(models) != 1 {
		t.Fatalf("models = %v", resp["models"])
	}
	if got := stringModelValue(models[0], "base_instructions"); got == "live instructions" {
		t.Fatal("the catalog template must win over a discovered entry")
	}
}
