package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestModelListingRunsTheListedHookBeforeAnswering(t *testing.T) {
	clientID := t.Name()
	modelRegistry := registry.GetGlobalRegistry()
	registry.OnModelsListed(func(context.Context) {
		modelRegistry.RegisterClient(clientID, "claude", []*registry.ModelInfo{{ID: "model-registered-by-the-hook"}})
	})
	t.Cleanup(func() {
		registry.OnModelsListed(nil)
		modelRegistry.UnregisterClient(clientID)
	})

	server := newTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer test-key")
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, request)

	var response struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	for _, model := range response.Data {
		if model.ID == "model-registered-by-the-hook" {
			return
		}
	}
	t.Fatalf("the listing did not include the model the hook registered: %s", recorder.Body.String())
}
