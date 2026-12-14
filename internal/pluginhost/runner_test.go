package pluginhost

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"compute-pilot-plugins/internal/plugin"
	"compute-pilot-plugins/internal/protocol"
)

type stubPlugin struct{}

func (stubPlugin) Manifest() plugin.PluginManifest {
	return plugin.PluginManifest{Name: "Stub", Type: "stub", Version: "0.1.0"}
}
func (stubPlugin) Init(context.Context, plugin.HostContext) error { return nil }
func (stubPlugin) Instances() []protocol.InstanceSummary          { return nil }
func (stubPlugin) Start(context.Context, protocol.StartRequest) (protocol.InstanceSummary, error) {
	return protocol.InstanceSummary{ID: "i1", State: protocol.StateReady}, nil
}
func (stubPlugin) Stop(context.Context, string, string) error { return nil }
func (stubPlugin) Invoke(_ context.Context, action string, _ protocol.ActionRequest) (protocol.ActionResponse, error) {
	return protocol.ActionResponse{PluginID: "stub", Action: action}, nil
}
func (stubPlugin) Shutdown(context.Context) error { return nil }
func (stubPlugin) UIAssets() (fs.FS, string) {
	return fstest.MapFS{"index.html": {Data: []byte("<h1>Stub UI</h1>")}}, "index.html"
}
func (stubPlugin) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

func TestHTTPHandlerAuthAPIAndUI(t *testing.T) {
	h := NewHTTPHandler(stubPlugin{}, newEmitterHub(), "secret-token", nil)

	// Missing token must be rejected
	reqNoAuth := httptest.NewRequest(http.MethodGet, "/_plugin/instances", nil)
	recNoAuth := httptest.NewRecorder()
	h.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", recNoAuth.Code)
	}

	// Valid token serves API and UI
	reqAPI := httptest.NewRequest(http.MethodGet, "/_plugin/api/ping", nil)
	reqAPI.Header.Set("Authorization", "Bearer secret-token")
	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK || recAPI.Body.String() != `{"ok":true}` {
		t.Fatalf("unexpected API response: %d %s", recAPI.Code, recAPI.Body.String())
	}

	reqUI := httptest.NewRequest(http.MethodGet, "/_plugin/ui/", nil)
	reqUI.Header.Set("Authorization", "Bearer secret-token")
	recUI := httptest.NewRecorder()
	h.ServeHTTP(recUI, reqUI)
	if recUI.Code != http.StatusOK || recUI.Body.String() != "<h1>Stub UI</h1>" {
		t.Fatalf("unexpected UI response: %d %s", recUI.Code, recUI.Body.String())
	}
}
