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
	SSHBin          string `json:"ssh_bin"`
	SSHHost         string `json:"ssh_host,omitempty"`
	SSHIdentityPub  string `json:"ssh_identity_pub,omitempty"`
	SSHIdentityKey  string `json:"ssh_identity_key,omitempty"`
	SessionName     string `json:"session_name"`
}

// UploadItem represents one file or inline payload to upload to a Colab VM.
type UploadItem struct {
	LocalPath  string
	Content    string
	RemotePath string
}

// TunnelSpec describes the SSH command used to forward a remote port to loopback.
type TunnelSpec struct {
	Bin      string
	Args     []string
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
	out, err := runStreaming(ctx, "[colab-new]", sink, c.cfg.ColabBin, args...)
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
		out, err := runBuffered(ctx, c.cfg.ColabBin, c.baseArgs("upload", "-s", session, localPath, item.RemotePath)...)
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
	defer os.Remove(tmpScript)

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
	out, err := runStreaming(ctx, prefix, sink, c.cfg.ColabBin, args...)
	if err != nil {
		return out, fmt.Errorf("colab exec failed: %w\n%s", err, out)
	}
	return out, nil
}

func (c *Client) DeleteRemoteFile(ctx context.Context, session, remotePath string) error {
	session = c.ResolveSession(session)
	_, err := runBuffered(ctx, c.cfg.ColabBin, c.baseArgs("rm", "-s", session, remotePath)...)
	return err
}

func (c *Client) Stop(ctx context.Context, session string) error {
	session = c.ResolveSession(session)
	out, err := runBuffered(ctx, c.cfg.ColabBin, c.baseArgs("stop", "-s", session)...)
	if err != nil {
		return fmt.Errorf("colab stop failed: %w\n%s", err, out)
	}
	return nil
}

func (c *Client) Usage(ctx context.Context) (UsageInfo, error) {
	out, err := runBuffered(ctx, c.cfg.ColabBin, c.baseArgs("usage")...)
	info := ParseUsageText(out)
	if err != nil {
		return info, fmt.Errorf("colab usage failed: %w", err)
	}
	return info, nil
}

// BuildTunnelSpec constructs either the configured SSH alias (only for default session on port 8188)
// or a portable ProxyCommand tunnel supporting arbitrary concurrent sessions and ports.
func (c *Client) BuildTunnelSpec(session, localURL string, remotePort int) TunnelSpec {
	session = c.ResolveSession(session)
	if strings.TrimSpace(localURL) == "" {
		localURL = fmt.Sprintf("http://127.0.0.1:%d", remotePort)
	}
	if remotePort <= 0 {
		remotePort = 8188
	}

	useAlias := strings.TrimSpace(c.cfg.SSHHost) != "" &&
		session == c.cfg.SessionName &&
		strings.HasSuffix(localURL, ":8188") &&
		remotePort == 8188
	if useAlias {
		return TunnelSpec{
			Bin: c.cfg.SSHBin,
			Args: []string{
				"-N",
				"-o", "BatchMode=yes",
				"-o", "ExitOnForwardFailure=yes",
				"-o", fmt.Sprintf("ConnectTimeout=%d", int(protocol.SSHConnectTimeout.Seconds())),
				c.cfg.SSHHost,
			},
			LocalURL: localURL,
		}
	}

	localBind := fmt.Sprintf("127.0.0.1:%d", remotePort)
	if u, err := url.Parse(localURL); err == nil && u.Host != "" {
		localBind = u.Host
	}
	proxyParts := []string{
		filepath.ToSlash(c.cfg.ColabBin), "ssh", "--proxy-mode", "-s", session,
	}
	if strings.TrimSpace(c.cfg.SSHIdentityPub) != "" {
		proxyParts = append(proxyParts, "-i", filepath.ToSlash(c.cfg.SSHIdentityPub))
	}
	args := []string{
		"-N",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StrictHostKeyChecking=no",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", fmt.Sprintf("ConnectTimeout=%d", int(protocol.SSHConnectTimeout.Seconds())),
		"-o", "ProxyCommand=" + strings.Join(proxyParts, " "),
		"-L", fmt.Sprintf("%s:127.0.0.1:%d", localBind, remotePort),
	}
	if strings.TrimSpace(c.cfg.SSHIdentityKey) != "" {
		args = append(args, "-i", c.cfg.SSHIdentityKey, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, "root@colab-"+session)
	return TunnelSpec{
		Bin:      c.cfg.SSHBin,
		Args:     args,
		LocalURL: localURL,
	}
}

// StartTunnelSupervisor launches an auto-reconnecting SSH port forward until ctx is cancelled.
func StartTunnelSupervisor(ctx context.Context, spec TunnelSpec, onState func(alive bool), onLog func(line string)) {
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...)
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
				select {
				case <-ctx.Done():
					return
				case <-time.After(protocol.TunnelRetryBackoff):
					continue
				}
			}
			if onState != nil {
				onState(true)
			}
			err := cmd.Wait()
			sw.Flush()
			if onState != nil {
				onState(false)
			}
			if ctx.Err() != nil {
				return
			}
			if onLog != nil {
				onLog(fmt.Sprintf("exited (%v); retrying", err))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(protocol.TunnelRetryBackoff):
			}
		}
	}()
}

func (c *Client) baseArgs(sub ...string) []string {
	var args []string
	if strings.TrimSpace(c.cfg.ColabConfigPath) != "" {
		args = append(args, "--config", c.cfg.ColabConfigPath)
	}
	args = append(args, sub...)
	return args
}

func runBuffered(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func runStreaming(ctx context.Context, prefix string, sink LogSink, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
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
