package plugin

import (
	"context"
	"io/fs"
	"net/http"

	"compute-pilot-plugins/internal/protocol"
)

// PluginManifest describes the static identity and declared capabilities of a vertical scenario plugin.
type PluginManifest struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Actions     []string `json:"actions,omitempty"`
}

// EventEmitter lets a plugin broadcast state updates and log lines through the host's WebSocket bus.
type EventEmitter interface {
	NotifyInstancesChanged()
	EmitEvent(event string, payload any)
	EmitLog(pluginID, line string)
}

// HostContext supplies the minimal, domain-blind resources provided by the microkernel host to a plugin.
type HostContext struct {
	PluginID      string
	DataDir       string
	GlobalDataDir string
	OutputDir     string
	WorkflowsDir  string
	Events        EventEmitter
	AllocatePort  func(preferred int) (int, error)
}

// ScenarioPlugin is the single, unified contract implemented by every compute-pilot plugin.
// Each plugin is a self-contained vertical slice owning its own compute, transport, persistence,
// watchdog/rescue policy (if any), private data, private routes, and optional self-hosted UI.
type ScenarioPlugin interface {
	Manifest() PluginManifest
	Init(ctx context.Context, host HostContext) error
	Instances() []protocol.InstanceSummary
	Start(ctx context.Context, req protocol.StartRequest) (protocol.InstanceSummary, error)
	Stop(ctx context.Context, instanceID string, reason string) error
	Invoke(ctx context.Context, action string, req protocol.ActionRequest) (protocol.ActionResponse, error)
	Shutdown(ctx context.Context) error
}

// UIProvider is an optional interface implemented by plugins that bundle their own Web UI.
// Host serves the filesystem under /plugins/<plugin-id>/ui/*.
type UIProvider interface {
	UIAssets() (fs.FS, string)
}

// UIHandlerProvider is an optional interface implemented by out-of-process plugins
// that serve their Web UI over an HTTP handler mounted under /plugins/<plugin-id>/ui/*.
type UIHandlerProvider interface {
	UIHandler() http.Handler
}

// HTTPRouteProvider is an optional interface implemented by plugins that expose private HTTP routes.
// Host mounts the handler under /api/plugins/<plugin-id>/* behind unified loopback authentication.
type HTTPRouteProvider interface {
	HTTPHandler() http.Handler
}
