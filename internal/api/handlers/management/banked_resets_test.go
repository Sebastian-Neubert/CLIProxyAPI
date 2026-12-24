package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCredentialListingShowsBankedResets(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	registerRuntimeAuth(t, manager, &coreauth.Auth{ID: "banked-codex", Provider: "codex"})
	auth, _ := manager.GetByID("banked-codex")
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	entry := func(v8 bool) ojson.Result {
		t.Helper()
		raw, errMarshal := json.Marshal(h.buildAuthFileEntry(auth, authFileQuotaContext{v8: v8}))
		if errMarshal != nil {
			t.Fatalf("marshal entry: %v", errMarshal)
		}
		return ojson.ParseBytes(raw)
	}

	if entry(true).Get("banked_resets").Exists() {
		t.Fatal("banked_resets is listed before the first read")
	}
	observedAt := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	manager.SetBankedResets("banked-codex", &coreauth.BankedResetSnapshot{ObservedAt: observedAt, Payload: json.RawMessage(`{"available_count":2,"credits":[]}`)})
	resets := entry(true).Get("banked_resets")
	if resets.Get("observed_at").String() != "2026-12-24T08:00:00Z" || !resets.Get("auto_use").Bool() || resets.Get("payload.available_count").Int() != 2 {
		t.Fatalf("banked_resets = %s", resets.Raw)
	}
	if entry(false).Get("banked_resets").Exists() {
		t.Fatal("the frozen v0 listing has a new field")
	}
	off := false
	h.cfg.Routing.AutoUseExpiringResets = &off
	if entry(true).Get("banked_resets.auto_use").Bool() {
		t.Fatal("auto_use ignores the config")
	}
}

func TestResetQuotaInvalidatesBankedResets(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	registerRuntimeAuth(t, manager, &coreauth.Auth{ID: "banked-reset", Provider: "codex"})
	manager.SetBankedResets("banked-reset", &coreauth.BankedResetSnapshot{ObservedAt: time.Now().Add(-time.Minute)})
	auth, _ := manager.GetByID("banked-reset")
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	reset := func(path string, v8 bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		ginCtx, _ := gin.CreateTestContext(rec)
		ginCtx.Set(ConfigV8ContextKey, v8)
		ginCtx.Request = httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, strings.NewReader(`{"auth_index":"`+auth.EnsureIndex()+`"}`))
		h.ResetQuota(ginCtx)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body %s", path, rec.Code, rec.Body.String())
		}
	}
	reset("/v0/management/reset-quota", false)
	if manager.BankedResets("banked-reset") == nil {
		t.Fatal("the frozen v0 route drops the list")
	}
	reset("/v8/management/routing/cooldown/reset", true)
	if manager.BankedResets("banked-reset") != nil {
		t.Fatal("the list from before the reset is still shown")
	}
}
