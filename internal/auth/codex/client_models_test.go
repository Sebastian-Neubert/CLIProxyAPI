package codex

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchClientModelsSendsLoginHeadersAndClientVersion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("client_version"); got != "0.177.1" {
			t.Errorf("client_version = %q", got)
		}
		for header, want := range map[string]string{
			"Authorization":      "Bearer token-1",
			"Chatgpt-Account-Id": "account-1",
			"User-Agent":         "ua-1",
			"Originator":         "codex-tui",
		} {
			if got := r.Header.Get(header); got != want {
				t.Errorf("%s = %q, want %q", header, got, want)
			}
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-a","visibility":"list"},{"visibility":"list"},{"slug":"  "}]}`))
	}))
	defer server.Close()

	models, errFetch := FetchClientModels(t.Context(), server.Client(), ClientModelsRequest{
		BaseURL:       server.URL + "/backend-api/codex/",
		AccessToken:   "token-1",
		AccountID:     "account-1",
		ClientVersion: "0.177.1",
		UserAgent:     "ua-1",
		Originator:    "codex-tui",
	})
	if errFetch != nil {
		t.Fatalf("FetchClientModels: %v", errFetch)
	}
	if len(models) != 1 || models[0]["slug"] != "gpt-a" {
		t.Fatalf("models = %v, want only gpt-a", models)
	}
}

func TestFetchClientModelsReportsHTTPStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	_, errFetch := FetchClientModels(t.Context(), server.Client(), ClientModelsRequest{BaseURL: server.URL, AccessToken: "expired"})
	var statusErr *ClientModelsHTTPError
	if !errors.As(errFetch, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("error = %v, want 401 ClientModelsHTTPError", errFetch)
	}
}

func TestFetchClientModelsRequiresToken(t *testing.T) {
	if _, errFetch := FetchClientModels(t.Context(), http.DefaultClient, ClientModelsRequest{}); errFetch == nil {
		t.Fatal("expected an error without an access token")
	}
}

func TestParseClientModelsRejectsMissingModels(t *testing.T) {
	if _, errParse := ParseClientModels([]byte(`{}`)); errParse == nil {
		t.Fatal("expected an error for a body without models")
	}
}
