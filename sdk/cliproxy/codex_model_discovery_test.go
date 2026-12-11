package cliproxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const codexDiscoveryTestResponse = `{"models":[
 {"slug":"gpt-99.1-astra","display_name":"GPT-99.1-Astra","visibility":"list","priority":1,"context_window":272000,
  "input_modalities":["text","image","audio"],
  "supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"persistent"}]},
 {"slug":"gpt-99.1-hidden","visibility":"hide","supported_reasoning_levels":[{"effort":"low"}]},
 {"slug":"gpt-6.2-astra","display_name":"Live GPT-6.2-Astra","visibility":"list"}
]}`

func newCodexDiscoveryTestService(t *testing.T, handler http.HandlerFunc) (*Service, *coreauth.Auth) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	auth, errRegister := manager.Register(t.Context(), &coreauth.Auth{
		ID: "codex-discovery-test", Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"plan_type": "plus", "base_url": server.URL + "/backend-api/codex"},
		Metadata:   map[string]any{"access_token": "token-1", "account_id": "account-1"},
	})
	if errRegister != nil {
		t.Fatalf("Register: %v", errRegister)
	}
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(auth.ID)
		internalregistry.SetCodexDiscoveredClientModels(nil)
	})
	svc.registerModelsForAuth(t.Context(), auth)
	return svc, auth
}

func registeredModel(authID, modelID string) *ModelInfo {
	for _, model := range GlobalModelRegistry().GetModelsForClient(authID) {
		if model.ID == modelID {
			return model
		}
	}
	return nil
}

func TestCodexModelDiscoveryRegistersUncatalogedModels(t *testing.T) {
	var requests atomic.Int32
	svc, auth := newCodexDiscoveryTestService(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/backend-api/codex/models" || r.URL.Query().Get("client_version") == "" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer token-1" || r.Header.Get("Chatgpt-Account-Id") != "account-1" {
			t.Errorf("missing login headers")
		}
		_, _ = w.Write([]byte(codexDiscoveryTestResponse))
	})
	if registeredModel(auth.ID, "gpt-99.1-astra") != nil {
		t.Fatal("model registered before discovery")
	}
	planCount := len(GlobalModelRegistry().GetModelsForClient(auth.ID))

	svc.refreshCodexDiscoveredModels(t.Context())

	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	model := registeredModel(auth.ID, "gpt-99.1-astra")
	if model == nil {
		t.Fatal("discovered model not registered")
	}
	if model.Thinking == nil || !slices.Equal(model.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("thinking = %+v", model.Thinking)
	}
	if model.NativeCapabilities == nil || model.NativeCapabilities.WebSearch == nil {
		t.Fatal("expected native capabilities inherited from the astra family")
	}
	if registeredModel(auth.ID, "gpt-99.1-hidden") != nil {
		t.Fatal("hidden model must not be registered")
	}
	if got := len(GlobalModelRegistry().GetModelsForClient(auth.ID)); got != planCount+1 {
		t.Fatalf("registered %d models, want plan models + 1 (%d)", got, planCount+1)
	}
	if catalog := registeredModel(auth.ID, "gpt-6.2-astra"); catalog == nil || catalog.DisplayName == "Live GPT-6.2-Astra" {
		t.Fatal("catalog entry must win over the live entry")
	}
	if _, ok := internalregistry.LookupCodexDiscoveredClientModel("gpt-99.1-astra"); !ok {
		t.Fatal("live entry not published as Codex app template")
	}
}

func TestCodexModelDiscoveryKeepsModelsWhenPollFails(t *testing.T) {
	var fail atomic.Bool
	svc, auth := newCodexDiscoveryTestService(t, func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(codexDiscoveryTestResponse))
	})
	svc.refreshCodexDiscoveredModels(t.Context())
	fail.Store(true)
	svc.refreshCodexDiscoveredModels(t.Context())

	if registeredModel(auth.ID, "gpt-99.1-astra") == nil {
		t.Fatal("a failed poll must keep the last discovered models")
	}
}

func TestCodexModelDiscoveryDropsRemovedLogins(t *testing.T) {
	svc, auth := newCodexDiscoveryTestService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(codexDiscoveryTestResponse))
	})
	svc.refreshCodexDiscoveredModels(t.Context())

	disabled := auth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	if _, errUpdate := svc.coreManager.Update(t.Context(), disabled); errUpdate != nil {
		t.Fatalf("Update: %v", errUpdate)
	}
	svc.refreshCodexDiscoveredModels(t.Context())

	if entries := svc.codexDiscovery.entries(auth.ID); entries != nil {
		t.Fatalf("entries for disabled login = %v", entries)
	}
	if _, ok := internalregistry.LookupCodexDiscoveredClientModel("gpt-99.1-astra"); ok {
		t.Fatal("template of a removed login still published")
	}
}

func TestCodexDiscoveryEligibility(t *testing.T) {
	oauth := &coreauth.Auth{ID: "a", Provider: "codex", Metadata: map[string]any{"access_token": "t"}}
	if !codexDiscoveryEligible(oauth) {
		t.Fatal("ChatGPT login should be eligible")
	}
	for name, auth := range map[string]*coreauth.Auth{
		"api key":  {ID: "b", Provider: "codex", Attributes: map[string]string{coreauth.AttributeAPIKey: "sk"}, Metadata: map[string]any{"access_token": "t"}},
		"disabled": {ID: "c", Provider: "codex", Disabled: true, Metadata: map[string]any{"access_token": "t"}},
		"no token": {ID: "d", Provider: "codex"},
		"claude":   {ID: "e", Provider: "claude", Metadata: map[string]any{"access_token": "t"}},
	} {
		if codexDiscoveryEligible(auth) {
			t.Errorf("%s should not be eligible", name)
		}
	}
}
