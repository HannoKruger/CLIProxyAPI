package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	claudeLiveModelsMaxAge       = 10 * time.Minute
	claudeLiveModelsFetchTimeout = 10 * time.Second
	claudeDefaultBaseURL         = "https://api.anthropic.com"
	claudeOAuthTokenPrefix       = "sk-ant-oat"
)

// claudeLiveModelIDsByAuth holds, per Claude credential, the model ids Anthropic's
// /v1/models reported on the last successful fetch. The shared catalog keeps
// retired models and lags new releases, so registration trusts this list instead
// whenever one is known.
var claudeLiveModelIDsByAuth = struct {
	sync.RWMutex
	ids map[string][]string
}{ids: map[string][]string{}}

func claudeLiveModelIDs(authID string) []string {
	claudeLiveModelIDsByAuth.RLock()
	defer claudeLiveModelIDsByAuth.RUnlock()
	return claudeLiveModelIDsByAuth.ids[authID]
}

func storeClaudeLiveModelIDs(authID string, ids []string) (changed bool) {
	claudeLiveModelIDsByAuth.Lock()
	defer claudeLiveModelIDsByAuth.Unlock()
	if slices.Equal(claudeLiveModelIDsByAuth.ids[authID], ids) {
		return false
	}
	claudeLiveModelIDsByAuth.ids[authID] = ids
	return true
}

// withClaudeLiveModels keeps the catalog entries Anthropic still serves and adds a
// plain entry for every served model the catalog does not know yet. With no live
// list it returns the catalog unchanged.
func withClaudeLiveModels(catalog []*ModelInfo, liveIDs []string) []*ModelInfo {
	if len(liveIDs) == 0 {
		return catalog
	}
	served := make(map[string]bool, len(liveIDs))
	for _, id := range liveIDs {
		served[id] = true
	}
	models := make([]*ModelInfo, 0, len(liveIDs))
	known := make(map[string]bool, len(catalog))
	for _, model := range catalog {
		if model != nil && served[model.ID] {
			models = append(models, model)
			known[model.ID] = true
		}
	}
	for _, id := range liveIDs {
		if !known[id] {
			models = append(models, &ModelInfo{ID: id, Object: "model", OwnedBy: "anthropic", Type: "claude", DisplayName: id})
		}
	}
	return models
}

func fetchClaudeModelIDs(ctx context.Context, client *http.Client, baseURL, credential string) ([]string, error) {
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/models?limit=1000", nil)
	if errRequest != nil {
		return nil, errRequest
	}
	request.Header.Set("anthropic-version", "2023-06-01")
	if strings.HasPrefix(credential, claudeOAuthTokenPrefix) {
		request.Header.Set("Authorization", "Bearer "+credential)
		request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else {
		request.Header.Set("x-api-key", credential)
	}
	response, errDo := client.Do(request)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = response.Body.Close() }()
	body, errRead := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if errRead != nil {
		return nil, errRead
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("claude model list: status %d", response.StatusCode)
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if errDecode := json.Unmarshal(body, &listing); errDecode != nil {
		return nil, errDecode
	}
	ids := make([]string, 0, len(listing.Data))
	for _, model := range listing.Data {
		if id := strings.TrimSpace(model.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("claude model list: empty")
	}
	slices.Sort(ids)
	return ids, nil
}

var claudeLiveModelsRefresh = struct {
	sync.Mutex
	lastAttempt time.Time
}{}

// startClaudeLiveModels fetches the lists once at startup, then again only when a
// client lists models and the last attempt is older than claudeLiveModelsMaxAge.
func (s *Service) startClaudeLiveModels(ctx context.Context) {
	go s.refreshClaudeLiveModelsIfOlderThan(ctx, 0)
	registry.OnModelsListed(s.refreshClaudeLiveModelsOnListing)
}

func (s *Service) refreshClaudeLiveModelsOnListing(requestCtx context.Context) {
	s.refreshClaudeLiveModelsIfOlderThan(context.WithoutCancel(requestCtx), claudeLiveModelsMaxAge)
}

func (s *Service) refreshClaudeLiveModelsIfOlderThan(ctx context.Context, maxAge time.Duration) {
	claudeLiveModelsRefresh.Lock()
	defer claudeLiveModelsRefresh.Unlock()
	if !claudeLiveModelsRefresh.lastAttempt.IsZero() && time.Since(claudeLiveModelsRefresh.lastAttempt) < maxAge {
		return
	}
	claudeLiveModelsRefresh.lastAttempt = time.Now()
	s.refreshClaudeLiveModels(ctx)
}

func (s *Service) refreshClaudeLiveModels(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	for _, auth := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || auth.Disabled || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
			continue
		}
		s.refreshClaudeLiveModelsForAuth(ctx, auth)
	}
}

func (s *Service) refreshClaudeLiveModelsForAuth(ctx context.Context, auth *coreauth.Auth) {
	credential, baseURL := claudeCredential(auth)
	if credential == "" {
		return
	}
	fetchCtx, cancel := context.WithTimeout(ctx, claudeLiveModelsFetchTimeout)
	defer cancel()
	client := helps.NewUtlsHTTPClient(fetchCtx, s.currentConfig(), auth, claudeLiveModelsFetchTimeout)
	ids, errFetch := fetchClaudeModelIDs(fetchCtx, client, baseURL, credential)
	if errFetch != nil {
		log.Warnf("claude live models: keeping the previous list for %s: %v", auth.ID, errFetch)
		return
	}
	if storeClaudeLiveModelIDs(auth.ID, ids) {
		log.Infof("claude live models: %s serves %d models", auth.ID, len(ids))
		s.registerModelsForAuth(ctx, auth)
	}
}

func claudeCredential(auth *coreauth.Auth) (credential, baseURL string) {
	baseURL = claudeDefaultBaseURL
	if auth.Attributes != nil {
		credential = strings.TrimSpace(auth.Attributes["api_key"])
		if configured := strings.TrimSpace(auth.Attributes["base_url"]); configured != "" {
			baseURL = configured
		}
	}
	if credential == "" {
		credential = strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "access_token"))
	}
	return credential, baseURL
}
