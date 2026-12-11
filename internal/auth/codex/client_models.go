package codex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/json"
)

// DefaultClientModelsBaseURL is the ChatGPT Codex backend that serves the
// account-specific model list used by the Codex app.
const DefaultClientModelsBaseURL = "https://chatgpt.com/backend-api/codex"

// clientModelsMaxBytes bounds the response; entries embed long instructions.
const clientModelsMaxBytes = 32 << 20

// ClientModelsRequest describes one GET /models call for a ChatGPT login.
type ClientModelsRequest struct {
	BaseURL       string
	AccessToken   string
	AccountID     string
	ClientVersion string
	UserAgent     string
	Originator    string
}

// ClientModelsHTTPError reports a non-200 answer from the models endpoint.
type ClientModelsHTTPError struct {
	StatusCode int
}

func (e *ClientModelsHTTPError) Error() string {
	return fmt.Sprintf("codex models: unexpected status %d", e.StatusCode)
}

// FetchClientModels returns the raw model entries the Codex backend lists for
// the login. The backend hides models newer than ClientVersion.
func FetchClientModels(ctx context.Context, client *http.Client, req ClientModelsRequest) ([]map[string]any, error) {
	if client == nil {
		return nil, fmt.Errorf("codex models: nil http client")
	}
	token := strings.TrimSpace(req.AccessToken)
	if token == "" {
		return nil, fmt.Errorf("codex models: missing access token")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultClientModelsBaseURL
	}
	endpoint := baseURL + "/models?client_version=" + url.QueryEscape(strings.TrimSpace(req.ClientVersion))

	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errRequest != nil {
		return nil, fmt.Errorf("codex models: build request: %w", errRequest)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/json")
	if accountID := strings.TrimSpace(req.AccountID); accountID != "" {
		httpReq.Header.Set("Chatgpt-Account-Id", accountID)
	}
	if userAgent := strings.TrimSpace(req.UserAgent); userAgent != "" {
		httpReq.Header.Set("User-Agent", userAgent)
	}
	if originator := strings.TrimSpace(req.Originator); originator != "" {
		httpReq.Header.Set("Originator", originator)
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return nil, fmt.Errorf("codex models: request failed: %w", errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &ClientModelsHTTPError{StatusCode: resp.StatusCode}
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, clientModelsMaxBytes))
	if errRead != nil {
		return nil, fmt.Errorf("codex models: read body: %w", errRead)
	}
	return ParseClientModels(body)
}

// ParseClientModels decodes a /models response into raw entries that carry a slug.
func ParseClientModels(body []byte) ([]map[string]any, error) {
	var payload struct {
		Models []map[string]any `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return nil, fmt.Errorf("codex models: decode body: %w", errUnmarshal)
	}
	if payload.Models == nil {
		return nil, fmt.Errorf("codex models: missing models array")
	}
	models := make([]map[string]any, 0, len(payload.Models))
	for _, model := range payload.Models {
		if model == nil {
			continue
		}
		if slug, _ := model["slug"].(string); strings.TrimSpace(slug) == "" {
			continue
		}
		models = append(models, model)
	}
	return models, nil
}
