package colab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/colab/assets"
)

// ClientConfig configures a reusable Google Colab CLI + SSH client.
type ClientConfig struct {
	ColabBin        string `json:"colab_bin"`
	ColabConfigPath string `json:"colab_config_path,omitempty"`
	AuthMode        string `json:"auth_mode,omitempty"`
	CredentialsPath string `json:"credentials_path,omitempty"`
	SSHBin          string `json:"ssh_bin"`
	SSHHost         string `json:"ssh_host,omitempty"`
	SSHIdentityPub  string `json:"ssh_identity_pub,omitempty"`
	SSHIdentityKey  string `json:"ssh_identity_key,omitempty"`
	SessionName     string `json:"session_name"`
}

// WhoAmIInfo holds identity details parsed from `colab whoami`.
type WhoAmIInfo struct {
	AuthProvider string   `json:"auth_provider,omitempty"`
	Email        string   `json:"email,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	Raw          string   `json:"raw,omitempty"`
}

// UploadItem represents one file or inline payload to upload to a Colab VM.
type UploadItem struct {
	LocalPath  string
	Content    string
	RemotePath string
}

// PortForward specifies an additional local-to-remote loopback TCP forward over the same SSH tunnel.
type PortForward struct {
	LocalAddr  string
	RemotePort int
}

// TunnelSpec describes the SSH command used to forward remote ports to loopback.
type TunnelSpec struct {
	Bin      string
	Args     []string
	Env      []string
	LocalURL string
}

// LogSink receives streamed stdout/stderr lines during Colab operations.
type LogSink func(prefix, line string)

// Client encapsulates all Google Colab runtime CLI and SSH tunnel operations.
type Client struct {
	cfg ClientConfig
}

func NewClient(cfg ClientConfig) *Client {
	if strings.TrimSpace(cfg.ColabBin) == "" {
		cfg.ColabBin = "colab"
	}
	if strings.TrimSpace(cfg.SSHBin) == "" {
		cfg.SSHBin = "ssh"
	}
	if strings.TrimSpace(cfg.SessionName) == "" {
		cfg.SessionName = "compute"
	}
	return &Client{cfg: cfg}
}

// WithIsolatedADC returns a derived client that authenticates solely via the
// specified Google ADC authorized_user file and isolated sessions state file,
// never reading or writing the system OS keyring or default ~/.config/colab-cli.
func (c *Client) WithIsolatedADC(credentialsPath, sessionsPath string) *Client {
	derived := c.cfg
	derived.AuthMode = "adc"
	derived.CredentialsPath = strings.TrimSpace(credentialsPath)
	derived.ColabConfigPath = strings.TrimSpace(sessionsPath)
	// Always bypass global ~/.ssh/config host aliases so the tunnel ProxyCommand
	// carries the isolated --auth adc --config flags and GOOGLE_APPLICATION_CREDENTIALS.
	derived.SSHHost = ""
	return NewClient(derived)
}

// WithSSHIdentity returns a derived client pinned to explicit SSH keypair files
// (such as the plugin's portable Ed25519 keypair under DataDir/ssh/) and bypasses
// any host ~/.ssh/config alias shortcuts so the keypair is always honored cleanly.
func (c *Client) WithSSHIdentity(keyPath, pubPath string) *Client {
	derived := c.cfg
	derived.SSHIdentityKey = strings.TrimSpace(keyPath)
	derived.SSHIdentityPub = strings.TrimSpace(pubPath)
	derived.SSHHost = ""
	return NewClient(derived)
}

func (c *Client) WatchdogScript() string {
	return assets.WatchdogPy
}

func (c *Client) ResolveSession(s string) string {
	if trimmed := strings.TrimSpace(s); trimmed != "" {
		return trimmed
	}
	return c.cfg.SessionName
}

// Provision allocates a Colab runtime supporting all verified GPU, TPU, CPU, and --high-mem options.
func (c *Client) Provision(ctx context.Context, sessionName, hardware string, highMem bool, sink LogSink) (string, HardwareSpec, error) {
	session := c.ResolveSession(sessionName)
	subArgs, spec, err := BuildNewArgs(session, hardware, highMem)
	if err != nil {
		return "", HardwareSpec{}, err
	}
	args := c.baseArgs(subArgs...)
	out, err := runStreaming(ctx, "[colab-new]", sink, c.cmdEnv(), c.cfg.ColabBin, args...)
	if err != nil {
		return "", spec, fmt.Errorf("colab new (%s) failed: %w\n%s", spec.ID, err, out)
	}
	return session, spec, nil
}

func (c *Client) Upload(ctx context.Context, session string, items []UploadItem) error {
	session = c.ResolveSession(session)
	for _, item := range items {
		localPath := strings.TrimSpace(item.LocalPath)
		cleanupTmp := ""
		if localPath == "" {
			tmp, err := writeTempFile("colab-up-*", item.Content)
			if err != nil {
				return err
			}
			localPath = tmp
			cleanupTmp = tmp
		}
		out, err := runBuffered(ctx, c.cmdEnv(), c.cfg.ColabBin, c.baseArgs("upload", "-s", session, localPath, item.RemotePath)...)
		if cleanupTmp != "" {
			_ = os.Remove(cleanupTmp)
		}
		if err != nil {
			return fmt.Errorf("upload %s failed: %w\n%s", item.RemotePath, err, out)
		}
	}
	return nil
}

func (c *Client) Exec(ctx context.Context, session, script string, timeoutSec int, env map[string]string, prefix string, sink LogSink) (string, error) {
	session = c.ResolveSession(session)
	tmpScript, err := writeTempFile("colab-exec-*.py", script)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmpScript) }()

	if timeoutSec <= 0 {
		timeoutSec = 600
	}
	args := c.baseArgs("exec", "-s", session, "--timeout", strconv.Itoa(timeoutSec))
	for k, v := range env {
		if strings.TrimSpace(k) != "" && v != "" {
			args = append(args, "--env", k+"="+v)
		}
	}
	args = append(args, "-f", tmpScript)
	if strings.TrimSpace(prefix) == "" {
		prefix = "[colab-exec]"
	}
	out, err := runStreaming(ctx, prefix, sink, c.cmdEnv(), c.cfg.ColabBin, args...)
	if err != nil {
		return out, fmt.Errorf("colab exec failed: %w\n%s", err, out)
	}
	return out, nil
}

func (c *Client) DeleteRemoteFile(ctx context.Context, session, remotePath string) error {
	session = c.ResolveSession(session)
	_, err := runBuffered(ctx, c.cmdEnv(), c.cfg.ColabBin, c.baseArgs("rm", "-s", session, remotePath)...)
	return err
}

func (c *Client) Stop(ctx context.Context, session string) error {
	session = c.ResolveSession(session)
	out, err := runBuffered(ctx, c.cmdEnv(), c.cfg.ColabBin, c.baseArgs("stop", "-s", session)...)
	if err != nil {
		return fmt.Errorf("colab stop failed: %w\n%s", err, out)
	}
	return nil
}

func (c *Client) Usage(ctx context.Context) (UsageInfo, error) {
	out, err := runBuffered(ctx, c.cmdEnv(), c.cfg.ColabBin, c.baseArgs("usage")...)
	info := ParseUsageText(out)
	if err != nil {
		return info, fmt.Errorf("colab usage failed: %w", err)
	}
	return info, nil
}

func (c *Client) WhoAmI(ctx context.Context) (WhoAmIInfo, error) {
	out, err := runBuffered(ctx, c.cmdEnv(), c.cfg.ColabBin, c.baseArgs("whoami")...)
	info := ParseWhoAmIText(out)
	if err != nil {
		return info, fmt.Errorf("colab whoami failed: %w\n%s", err, strings.TrimSpace(out))
	}
	return info, nil
}

// ParseWhoAmIText extracts provider, email, and scopes from `colab whoami` output.
func ParseWhoAmIText(raw string) WhoAmIInfo {
	info := WhoAmIInfo{Raw: strings.TrimSpace(raw)}
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "auth provider:"):
			info.AuthProvider = strings.TrimSpace(trimmed[len("auth provider:"):])
		case strings.HasPrefix(lower, "email:"):
			val := strings.TrimSpace(trimmed[len("email:"):])
			if val != "" && !strings.HasPrefix(val, "<") {
				info.Email = val
			}
		case strings.HasPrefix(trimmed, "- "):
			if sc := strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")); sc != "" {
				info.Scopes = append(info.Scopes, sc)
			}
		}
	}
	return info
}

// BuildTunnelSpec constructs either the configured SSH alias (only for default session on port 8188)
// or a portable ProxyCommand tunnel supporting arbitrary concurrent sessions and ports.
func (c *Client) BuildTunnelSpec(session, localURL string, remotePort int) TunnelSpec {
	return c.BuildTunnelSpecWithForwards(session, localURL, remotePort)
}

// BuildTunnelSpecWithForwards builds a single SSH tunnel command that forwards the primary
// ComfyUI port plus any additional loopback forwards (such as the remote model-download agent)
// over the exact same Colab SSH connection.
func (c *Client) BuildTunnelSpecWithForwards(session, localURL string, remotePort int, extraForwards ...PortForward) TunnelSpec {
	session = c.ResolveSession(session)
	if strings.TrimSpace(localURL) == "" {
		localURL = fmt.Sprintf("http://127.0.0.1:%d", remotePort)
	}
	if remotePort <= 0 {
		remotePort = 8188
	}

	extraArgs := make([]string, 0, len(extraForwards)*2)
	for _, fwd := range extraForwards {
		localAddr := strings.TrimSpace(fwd.LocalAddr)
		if localAddr == "" || fwd.RemotePort <= 0 {
			continue
		}
		extraArgs = append(extraArgs, "-L", fmt.Sprintf("%s:127.0.0.1:%d", localAddr, fwd.RemotePort))
	}

	isolated := strings.TrimSpace(c.cfg.AuthMode) != "" || strings.TrimSpace(c.cfg.ColabConfigPath) != "" || strings.TrimSpace(c.cfg.CredentialsPath) != ""
	useAlias := !isolated &&
		strings.TrimSpace(c.cfg.SSHHost) != "" &&
		session == c.cfg.SessionName &&
		strings.HasSuffix(localURL, ":8188") &&
		remotePort == 8188
	if useAlias {
		args := []string{
			"-N",
			"-o", "BatchMode=yes",
			"-o", "ExitOnForwardFailure=yes",
			"-o", fmt.Sprintf("ConnectTimeout=%d", int(protocol.SSHConnectTimeout.Seconds())),
		}
		args = append(args, extraArgs...)
		args = append(args, c.cfg.SSHHost)
		return TunnelSpec{
			Bin:      c.cfg.SSHBin,
			Args:     args,
			Env:      c.cmdEnv(),
			LocalURL: localURL,
		}
	}

	localBind := fmt.Sprintf("127.0.0.1:%d", remotePort)
	if u, err := url.Parse(localURL); err == nil && u.Host != "" {
		localBind = u.Host
	}
	proxyParts := []string{quoteProxyArg(filepath.ToSlash(c.cfg.ColabBin))}
	if mode := strings.TrimSpace(c.cfg.AuthMode); mode != "" {
		proxyParts = append(proxyParts, "--auth", mode)
	}
	if cfgPath := strings.TrimSpace(c.cfg.ColabConfigPath); cfgPath != "" {
		proxyParts = append(proxyParts, "--config", quoteProxyArg(filepath.ToSlash(cfgPath)))
	}
	proxyParts = append(proxyParts, "ssh", "--proxy-mode", "-s", session)
	if strings.TrimSpace(c.cfg.SSHIdentityPub) != "" {
		proxyParts = append(proxyParts, "-i", quoteProxyArg(filepath.ToSlash(c.cfg.SSHIdentityPub)))
	}
	args := []string{
		"-N",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=" + os.DevNull,
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", fmt.Sprintf("ConnectTimeout=%d", int(protocol.SSHConnectTimeout.Seconds())),
		"-o", "ProxyCommand=" + strings.Join(proxyParts, " "),
		"-L", fmt.Sprintf("%s:127.0.0.1:%d", localBind, remotePort),
	}
	args = append(args, extraArgs...)
	if strings.TrimSpace(c.cfg.SSHIdentityKey) != "" {
		args = append(args, "-i", c.cfg.SSHIdentityKey, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, "root@colab-"+session)
	return TunnelSpec{
		Bin:      c.cfg.SSHBin,
		Args:     args,
		Env:      c.cmdEnv(),
		LocalURL: localURL,
	}
}

// StartTunnelSupervisor launches an auto-reconnecting SSH port forward until ctx is cancelled.
func StartTunnelSupervisor(ctx context.Context, spec TunnelSpec, onState func(alive bool), onLog func(line string)) {
	go func() {
		for ctx.Err() == nil {
			runTunnelAttempt(ctx, spec, onState, onLog)
			if ctx.Err() != nil {
				return
			}
			if !waitTunnelBackoff(ctx, protocol.TunnelRetryBackoff) {
				return
			}
		}
	}()
}

func runTunnelAttempt(ctx context.Context, spec TunnelSpec, onState func(alive bool), onLog func(line string)) {
	cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...)
	configureCmdTreeCancel(cmd)
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	sw := &streamWriter{prefix: "[tunnel]", sink: func(_, line string) {
		if onLog != nil {
			onLog(line)
		}
	}}
	cmd.Stderr = sw
	if err := cmd.Start(); err != nil {
		if onLog != nil {
			onLog(fmt.Sprintf("start failed: %v", err))
		}
		return
	}
	if onState != nil {
		onState(true)
	}
	err := cmd.Wait()
	sw.Flush()
	if onState != nil {
		onState(false)
	}
	if ctx.Err() == nil && onLog != nil {
		onLog(fmt.Sprintf("exited (%v); retrying", err))
	}
}

func waitTunnelBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (c *Client) baseArgs(sub ...string) []string {
	var args []string
	if mode := strings.TrimSpace(c.cfg.AuthMode); mode != "" {
		args = append(args, "--auth", mode)
	}
	if strings.TrimSpace(c.cfg.ColabConfigPath) != "" {
		args = append(args, "--config", c.cfg.ColabConfigPath)
	}
	args = append(args, sub...)
	return args
}

func (c *Client) cmdEnv() []string {
	credPath := strings.TrimSpace(c.cfg.CredentialsPath)
	if credPath == "" {
		return nil
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "GOOGLE_APPLICATION_CREDENTIALS") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GOOGLE_APPLICATION_CREDENTIALS="+credPath)
	return out
}

func quoteProxyArg(s string) string {
	if strings.ContainsAny(s, " \t\"") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func runBuffered(ctx context.Context, env []string, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	configureCmdTreeCancel(cmd)
	if len(env) > 0 {
		cmd.Env = env
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func runStreaming(ctx context.Context, prefix string, sink LogSink, env []string, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	configureCmdTreeCancel(cmd)
	if len(env) > 0 {
		cmd.Env = env
	}
	sw := &streamWriter{prefix: prefix, sink: sink}
	cmd.Stdout = sw
	cmd.Stderr = sw
	err := cmd.Run()
	sw.Flush()
	return sw.String(), err
}

type streamWriter struct {
	mu     sync.Mutex
	prefix string
	sink   LogSink
	buf    bytes.Buffer
	all    bytes.Buffer
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.all.Write(p)
	_, _ = w.buf.Write(p)
	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			if len(line) > 0 {
				w.buf.WriteString(line)
			}
			break
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" && w.sink != nil {
			w.sink(w.prefix, trimmed)
		}
	}
	return len(p), nil
}

func (w *streamWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if trimmed := strings.TrimSpace(w.buf.String()); trimmed != "" && w.sink != nil {
		w.sink(w.prefix, trimmed)
	}
	w.buf.Reset()
}

func (w *streamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.all.String()
}

func writeTempFile(pattern, content string) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

var _ io.Writer = (*streamWriter)(nil)
