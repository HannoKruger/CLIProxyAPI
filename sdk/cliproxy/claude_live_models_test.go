package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func modelIDs(models []*ModelInfo) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func TestWithClaudeLiveModelsDropsRetiredAndAddsNewModels(t *testing.T) {
	catalog := []*ModelInfo{
		{ID: "claude-retired", Type: "claude", DisplayName: "Retired"},
		{ID: "claude-current", Type: "claude", DisplayName: "Current", MaxCompletionTokens: 64000},
	}

	models := withClaudeLiveModels(catalog, []string{"claude-current", "claude-new"})

	if got := modelIDs(models); !slices.Equal(got, []string{"claude-current", "claude-new"}) {
		t.Fatalf("model ids = %v", got)
	}
	if models[0] != catalog[1] {
		t.Fatalf("a served catalog model must keep its catalog metadata")
	}
	if models[1].Type != "claude" {
		t.Fatalf("a new model must register as a claude model, got type %q", models[1].Type)
	}
}

func TestWithClaudeLiveModelsKeepsCatalogWhenNoLiveListIsKnown(t *testing.T) {
	catalog := []*ModelInfo{{ID: "claude-a"}, {ID: "claude-b"}}

	if got := modelIDs(withClaudeLiveModels(catalog, nil)); !slices.Equal(got, []string{"claude-a", "claude-b"}) {
		t.Fatalf("model ids = %v", got)
	}
}

func TestFetchClaudeModelIDsAuthenticatesByCredentialKind(t *testing.T) {
	tests := []struct {
		name          string
		credential    string
		wantBearer    bool
		wantOAuthBeta bool
	}{
		{name: "subscription token", credential: "sk-ant-oat01-token", wantBearer: true, wantOAuthBeta: true},
		{name: "api key", credential: "sk-ant-api03-key"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				bearer := request.Header.Get("Authorization") == "Bearer "+test.credential
				apiKey := request.Header.Get("x-api-key") == test.credential
				oauthBeta := request.Header.Get("anthropic-beta") == "oauth-2025-04-20"
				if request.URL.Path != "/v1/models" || bearer != test.wantBearer || apiKey == test.wantBearer || oauthBeta != test.wantOAuthBeta {
					writer.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = writer.Write([]byte(`{"data":[{"id":"claude-b"},{"id":"claude-a"}],"has_more":false}`))
			}))
			defer server.Close()

			ids, err := fetchClaudeModelIDs(context.Background(), server.Client(), server.URL, test.credential)

			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if !slices.Equal(ids, []string{"claude-a", "claude-b"}) {
				t.Fatalf("ids = %v", ids)
			}
		})
	}
}

func TestFetchClaudeModelIDsFailsInsteadOfReturningAnEmptyList(t *testing.T) {
	responses := map[string]func(http.ResponseWriter){
		"error status": func(writer http.ResponseWriter) { writer.WriteHeader(http.StatusServiceUnavailable) },
		"empty list":   func(writer http.ResponseWriter) { _, _ = writer.Write([]byte(`{"data":[]}`)) },
	}
	for name, respond := range responses {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { respond(writer) }))
			defer server.Close()

			if ids, err := fetchClaudeModelIDs(context.Background(), server.Client(), server.URL, "sk-ant-oat01-token"); err == nil {
				t.Fatalf("expected an error, got ids %v", ids)
			}
		})
	}
}

func TestClaudeRegistrationPublishesOnlyTheLiveModels(t *testing.T) {
	catalog := registry.GetClaudeModels()
	if len(catalog) < 2 {
		t.Fatal("need two catalog Claude models")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: t.Name(), Provider: "claude"})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	storeClaudeLiveModelIDs(auth.ID, []string{catalog[1].ID, "claude-released-after-the-catalog"})
	t.Cleanup(func() { storeClaudeLiveModelIDs(auth.ID, nil) })

	service.registerModelsForAuth(context.Background(), auth)

	got := modelIDs(GlobalModelRegistry().GetModelsForClient(auth.ID))
	slices.Sort(got)
	want := []string{catalog[1].ID, "claude-released-after-the-catalog"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("registered models = %v, want %v", got, want)
	}
}

func TestClaudeLiveModelsRefreshOnlyWhenAListingFindsThemStale(t *testing.T) {
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_, _ = writer.Write([]byte(`{"data":[{"id":"claude-served"}]}`))
	}))
	defer server.Close()
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-api03-key", "base_url": server.URL},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(auth.ID)
		storeClaudeLiveModelIDs(auth.ID, nil)
		claudeLiveModelsRefresh.lastAttempt = time.Time{}
	})

	registry.OnModelsListed(service.refreshClaudeLiveModelsOnListing)
	t.Cleanup(func() { registry.OnModelsListed(nil) })
	registry.NotifyModelsListed(context.Background())
	registry.NotifyModelsListed(context.Background())
	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetches after two listings ten minutes apart at most = %d, want 1", got)
	}
	if got := modelIDs(GlobalModelRegistry().GetModelsForClient(auth.ID)); !slices.Equal(got, []string{"claude-served"}) {
		t.Fatalf("registered models = %v", got)
	}

	claudeLiveModelsRefresh.Lock()
	claudeLiveModelsRefresh.lastAttempt = time.Now().Add(-claudeLiveModelsMaxAge)
	claudeLiveModelsRefresh.Unlock()
	registry.NotifyModelsListed(context.Background())
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches after a stale listing = %d, want 2", got)
	}
}
