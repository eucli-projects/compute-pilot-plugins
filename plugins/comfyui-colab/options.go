package comfyuicolab

import (
	"encoding/json"
	"fmt"
	"strings"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/comfyui"
)

const PluginType = "comfyui-colab"

// Options holds scenario-specific configuration for the comfyui-colab vertical plugin.
type Options struct {
	ColabBin        string `json:"colab_bin"`
	ColabConfigPath string `json:"colab_config_path,omitempty"`
	SSHBin          string `json:"ssh_bin"`
	SSHHost         string `json:"ssh_host,omitempty"`
	SSHIdentityPub  string `json:"ssh_identity_pub,omitempty"`
	SSHIdentityKey  string `json:"ssh_identity_key,omitempty"`
	SessionName     string `json:"session_name"`

	RcloneBin    string `json:"rclone_bin"`
	RcloneConfig string `json:"rclone_config,omitempty"`
	DriveRemote  string `json:"drive_remote,omitempty"`
	RescueRemote string `json:"rescue_remote,omitempty"`
	DriveRoot    string `json:"drive_root"`

	DefaultHardware  string                            `json:"default_hardware"`
	DefaultProfile   string                            `json:"default_profile"`
	RemotePort       int                               `json:"remote_port"`
	DefaultLocalPort int                               `json:"default_local_port"`
	KeepVersions     int                               `json:"keep_versions"`
	Profiles         map[string]comfyui.ProfileOptions `json:"profiles"`

	LocalIdleSeconds   int `json:"local_idle_seconds"`
	RemoteIdleSeconds  int `json:"remote_idle_seconds"`
	RemoteGraceSeconds int `json:"remote_grace_seconds"`
	HardMaxSeconds     int `json:"hard_max_seconds"`
}

// StartParams defines the JSON payload accepted in StartRequest.Params by comfyui-colab.
type StartParams struct {
	AccountID       string   `json:"account_id,omitempty"`
	Profile         string   `json:"profile,omitempty"`
	Version         string   `json:"version,omitempty"`
	Hardware        string   `json:"hardware,omitempty"`
	HighMem         bool     `json:"high_mem,omitempty"`
	LocalPort       int      `json:"local_port,omitempty"`
	SelectedBundles []string `json:"selected_bundles,omitempty"`
	SelectedModels  []string `json:"selected_models,omitempty"`
	SkipAssets      bool     `json:"skip_assets,omitempty"`
}

// BuildAssetsParams defines the JSON payload for the "build-assets" action.
type BuildAssetsParams struct {
	AccountID        string            `json:"account_id,omitempty"`
	Profile          string            `json:"profile,omitempty"`
	Version          string            `json:"version,omitempty"`
	Hardware         string            `json:"hardware,omitempty"`
	HighMem          bool              `json:"high_mem,omitempty"`
	PackEnv          bool              `json:"pack_env"`
	Incremental      bool              `json:"incremental"`
	CustomNodes      []string          `json:"custom_nodes,omitempty"`
	Workflows        map[string]string `json:"workflows,omitempty"`
	WorkflowFiles    []string          `json:"workflow_files,omitempty"`
	ReplaceWorkflows bool              `json:"replace_workflows,omitempty"`
	KeepVersions     int               `json:"keep_versions,omitempty"`
	SkipSmokeCheck   bool              `json:"skip_smoke_check,omitempty"`
	ModelURL         string            `json:"model_url,omitempty"`
	ModelFilename    string            `json:"model_filename,omitempty"`
	ModelSubdir      string            `json:"model_subdir,omitempty"`
}

func ParseOptions(raw map[string]any) (Options, error) {
	opts := Options{
		ColabBin:           "colab",
		SSHBin:             "ssh",
		RcloneBin:          "rclone",
		SessionName:        "comfy",
		DriveRoot:          "ComfyUI_Colab",
		DefaultHardware:    "L4",
		DefaultProfile:     "image",
		RemotePort:         8188,
		DefaultLocalPort:   18188,
		KeepVersions:       protocol.DefaultKeepVersions,
		LocalIdleSeconds:   540,
		RemoteIdleSeconds:  780,
		RemoteGraceSeconds: 600,
		HardMaxSeconds:     0,
		Profiles: map[string]comfyui.ProfileOptions{
			"image": {},
		},
	}
	if len(raw) > 0 {
		b, err := json.Marshal(raw)
		if err != nil {
			return Options{}, fmt.Errorf("encode comfyui-colab options: %w", err)
		}
		if err := json.Unmarshal(b, &opts); err != nil {
			return Options{}, fmt.Errorf("decode comfyui-colab options: %w", err)
		}
	}
	if strings.TrimSpace(opts.ColabBin) == "" {
		opts.ColabBin = "colab"
	}
	if strings.TrimSpace(opts.SSHBin) == "" {
		opts.SSHBin = "ssh"
	}
	if strings.TrimSpace(opts.RcloneBin) == "" {
		opts.RcloneBin = "rclone"
	}
	if strings.TrimSpace(opts.SessionName) == "" {
		opts.SessionName = "comfy"
	}
	if strings.TrimSpace(opts.DriveRoot) == "" {
		opts.DriveRoot = "ComfyUI_Colab"
	}
	if strings.TrimSpace(opts.DefaultHardware) == "" {
		opts.DefaultHardware = "L4"
	}
	if opts.RemotePort <= 0 {
		opts.RemotePort = 8188
	}
	if opts.DefaultLocalPort <= 0 {
		opts.DefaultLocalPort = 18188
	}
	if opts.KeepVersions <= 0 {
		opts.KeepVersions = protocol.DefaultKeepVersions
	}
	if len(opts.Profiles) == 0 {
		opts.Profiles = map[string]comfyui.ProfileOptions{"image": {}}
	}
	if strings.TrimSpace(opts.DefaultProfile) == "" {
		for k := range opts.Profiles {
			opts.DefaultProfile = k
			break
		}
	}
	if opts.LocalIdleSeconds <= 0 || opts.RemoteIdleSeconds <= 0 {
		return Options{}, fmt.Errorf("comfyui-colab idle timeouts must be positive")
	}
	if opts.RemoteIdleSeconds <= opts.LocalIdleSeconds {
		return Options{}, fmt.Errorf("comfyui-colab violates staggered double-safety rule: remote_idle_seconds (%d) must exceed local_idle_seconds (%d)", opts.RemoteIdleSeconds, opts.LocalIdleSeconds)
	}
	if opts.HardMaxSeconds < 0 {
		return Options{}, fmt.Errorf("comfyui-colab hard_max_seconds must be non-negative (0 disables wall-clock cutoff)")
	}
	return opts, nil
}
