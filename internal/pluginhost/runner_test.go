package pluginhost

import (
	"bytes"
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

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

type blockingLifecyclePlugin struct {
	stubPlugin
	startedCh chan string
	releaseCh chan struct{}
	ctxSawErr atomic.Bool
	completed atomic.Int32
}

func (b *blockingLifecyclePlugin) runOp(name string, ctx context.Context) error {
	select {
	case b.startedCh <- name:
	default:
	}
	select {
	case <-ctx.Done():
		b.ctxSawErr.Store(true)
		return ctx.Err()
	case <-b.releaseCh:
		if ctx.Err() != nil {
			b.ctxSawErr.Store(true)
			return ctx.Err()
		}
		b.completed.Add(1)
		return nil
	}
}

func (b *blockingLifecyclePlugin) Start(ctx context.Context, _ protocol.StartRequest) (protocol.InstanceSummary, error) {
	if err := b.runOp("start", ctx); err != nil {
		return protocol.InstanceSummary{}, err
	}
	return protocol.InstanceSummary{ID: "p1", State: protocol.StateReady}, nil
}

func (b *blockingLifecyclePlugin) Stop(ctx context.Context, _, _ string) error {
	return b.runOp("stop", ctx)
}

func (b *blockingLifecyclePlugin) Invoke(ctx context.Context, action string, _ protocol.ActionRequest) (protocol.ActionResponse, error) {
	if err := b.runOp("invoke:"+action, ctx); err != nil {
		return protocol.ActionResponse{}, err
	}
	return protocol.ActionResponse{PluginID: "stub", Action: action}, nil
}

func TestPluginHostRunnerLifecycleEndpointsSurviveClientDisconnect(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{"/_plugin/start", "/_plugin/start", `{}`},
		{"/_plugin/stop", "/_plugin/stop", `{"instance_id":"p1","reason":"test"}`},
		{"/_plugin/invoke/build-assets", "/_plugin/invoke/build-assets", `{}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp := &blockingLifecyclePlugin{
				startedCh: make(chan string, 1),
				releaseCh: make(chan struct{}),
			}
			h := NewHTTPHandler(bp, newEmitterHub(), "tok", nil)
			ts := httptest.NewServer(h)
			defer ts.Close()

			reqCtx, cancelReq := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer tok")

			done := make(chan struct{})
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err == nil && resp != nil {
					_ = resp.Body.Close()
				}
				close(done)
			}()

			select {
			case <-bp.startedCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not enter plugin handler", tc.name)
			}

			// Abort client HTTP connection mid-flight!
			cancelReq()
			<-done
			time.Sleep(40 * time.Millisecond)
			if bp.ctxSawErr.Load() {
				t.Fatalf("%s: plugin runner cancelled op context on HTTP client abort!", tc.name)
			}

			close(bp.releaseCh)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && bp.completed.Load() == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			if bp.completed.Load() != 1 || bp.ctxSawErr.Load() {
				t.Fatalf("%s: plugin op failed to finish cleanly after client abort", tc.name)
			}
		})
	}
}
