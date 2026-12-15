package protocol

import (
	"encoding/json"
	"time"
)

// Semantic exit codes shared across thin CLI and automation callers.
const (
	ExitOK          = 0
	ExitUsage       = 2
	ExitUnavailable = 3
	ExitRuntime     = 4
)

// Common operational timeouts usable by host and CLI callers.
const (
	ProbeTimeout        = 3 * time.Second
	ShortControlTimeout = 15 * time.Second
	SSHConnectTimeout   = 20 * time.Second
	TunnelReadyTimeout  = 60 * time.Second
	PreStopSyncTimeout  = 30 * time.Second
	BootstrapTimeout    = 15 * time.Minute
	BuildAssetsTimeout  = 45 * time.Minute
	PollInterval        = 2 * time.Second
	OutputSyncInterval  = 5 * time.Second
	WatchdogInterval    = 20 * time.Second
	TunnelRetryBackoff  = 3 * time.Second
)

// Generic instance lifecycle states rendered uniformly by the host.
const (
	StateStopped  = "stopped"
	StateStarting = "starting"
	StateReady    = "ready"
	StateStopping = "stopping"
)

const (
	DefaultListenAddr     = "127.0.0.1:8189"
	DefaultPluginID       = "comfyui-colab"
	DefaultKeepVersions   = 3
	HeaderAPIKey          = "X-API-Key"
	ServerReadySignalPref = "[compute-pilotd] READY"
	ServerVersion         = "0.9.2"
)

// MetricItem is a plugin-defined display badge/metric rendered generically by host UIs.
type MetricItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// InstanceSummary is the domain-blind summary of any running instance reported by a plugin.
type InstanceSummary struct {
	ID        string       `json:"id"`
	PluginID  string       `json:"plugin_id"`
	Title     string       `json:"title,omitempty"`
	State     string       `json:"state"`
	AccessURL string       `json:"access_url,omitempty"`
	StartedAt time.Time    `json:"started_at,omitempty"`
	Tags      []string     `json:"tags,omitempty"`
	Metrics   []MetricItem `json:"metrics,omitempty"`
	LastError string       `json:"last_error,omitempty"`
}

// InstancesResponse aggregates all active instances across every registered scenario plugin.
type InstancesResponse struct {
	ServerVersion string            `json:"server_version"`
	ActiveCount   int               `json:"active_count"`
	Instances     []InstanceSummary `json:"instances"`
}

// PluginSummary describes one registered vertical scenario plugin.
type PluginSummary struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Actions     []string `json:"actions,omitempty"`
	HasUI       bool     `json:"has_ui"`
	UIURL       string   `json:"ui_url,omitempty"`
	APIBase     string   `json:"api_base,omitempty"`
	DataDir     string   `json:"data_dir,omitempty"`
}

// PluginsResponse lists all installed scenario plugins managed by compute-pilotd.
type PluginsResponse struct {
	DefaultPlugin string          `json:"default_plugin"`
	Plugins       []PluginSummary `json:"plugins"`
}

// StartRequest asks a target plugin to launch an instance with plugin-specific JSON params.
type StartRequest struct {
	PluginID   string          `json:"plugin_id,omitempty"`
	InstanceID string          `json:"instance_id,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
}

// StopRequest asks a target plugin (or the owner of InstanceID) to stop an instance.
type StopRequest struct {
	PluginID   string `json:"plugin_id,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ActionRequest invokes a named domain action exposed by a plugin.
type ActionRequest struct {
	PluginID   string          `json:"plugin_id,omitempty"`
	InstanceID string          `json:"instance_id,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
}

// ArtifactInfo describes an output file produced by an action.
type ArtifactInfo struct {
	Filename   string `json:"filename"`
	LocalPath  string `json:"local_path"`
	DownloadEP string `json:"download_endpoint,omitempty"`
	SizeBytes  int64  `json:"size_bytes"`
}

// ActionResponse returns a plugin-defined JSON result and optional artifacts.
type ActionResponse struct {
	PluginID   string          `json:"plugin_id"`
	InstanceID string          `json:"instance_id,omitempty"`
	Action     string          `json:"action"`
	DurationMs int64           `json:"duration_ms"`
	Data       json.RawMessage `json:"data,omitempty"`
	Artifacts  []ArtifactInfo  `json:"artifacts,omitempty"`
}

type ErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ServerEvent is pushed over local WebSocket to keep desktop and plugin UIs live without polling.
type ServerEvent struct {
	Type    string `json:"type"` // always "event"
	Event   string `json:"event"`
	Payload any    `json:"payload"`
}

// GuideTopicSummary describes one discoverable guide topic served by a scenario plugin.
type GuideTopicSummary struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	WhenToRead string `json:"when_to_read"`
	Source     string `json:"source,omitempty"`
	SourceName string `json:"source_name,omitempty"`
	Version    string `json:"version,omitempty"`
	Command    string `json:"command,omitempty"`
}

// GuideIndexResponse lists available multi-topic guides served by a scenario plugin.
type GuideIndexResponse struct {
	Source  string              `json:"source,omitempty"`
	Version string              `json:"version,omitempty"`
	Topics  []GuideTopicSummary `json:"topics"`
}

// GuideArticleResponse returns one full Markdown guide article alongside its metadata.
type GuideArticleResponse struct {
	GuideTopicSummary
	Content string `json:"content"`
}
