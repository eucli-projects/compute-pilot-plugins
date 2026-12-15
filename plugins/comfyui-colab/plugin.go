package comfyuicolab

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"compute-pilot-plugins/internal/plugin"
	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/internal/rescue"
	"compute-pilot-plugins/internal/watchdog"
	"compute-pilot-plugins/modules/colab"
	"compute-pilot-plugins/modules/comfyui"
	"compute-pilot-plugins/plugins/comfyui-colab/assets"
)

type runningInstance struct {
	mu             sync.Mutex
	id             string
	sessionName    string
	accountID      string
	accountLabel   string
	accountEmail   string
	state          string
	profile        string
	version        string
	hardware       string
	highMem        bool
	region         string
	regionLabel    string
	selectedModels []string
	localURL        string
	localPort       int
	agentPort       int
	agentURL        string
	agentToken      string
	startedAt       time.Time
	lastActivityAt  time.Time
	activeJobs      int
	lastError       string
	startBalance    *float64
	hourlyRate      float64
	tunnelCancel    context.CancelFunc
	tunnelAlive     bool
	bootCancel      context.CancelFunc
	runtimeCtx      context.Context
	runtimeCancel   context.CancelFunc
	stopRequested   bool
	startWaitCh     chan struct{}
	startErr        error
	downloads       map[string]*ModelDownloadProgress
	dlQueue         [][]comfyui.ModelSource
	dlWorkerRunning   bool
	dlPollRunning     bool
	lastComfyPromptID string
	syncMu            sync.Mutex
	syncedKeys      map[string]struct{}
}

// Plugin is the thin vertical scenario assembly composing modules/colab + modules/comfyui.
type Plugin struct {
	id         string
	opts       Options
	host       plugin.HostContext
	colabCli   *colab.Client
	accounts   *colab.AccountStore
	oauth      *colab.OAuthFlowManager
	ledger     *colab.LedgerStore
	driveCfg   *colab.DriveConfigStore
	driveCache *colab.DriveCacheStore
	models     *comfyui.ModelCatalogStore
	creds      *comfyui.CredentialsStore
	prefs      *PrefsStore

	mu              sync.Mutex
	instances       map[string]*runningInstance
	nextSeq         int
	lifecycleCtx      context.Context
	lifecycleCancel   context.CancelFunc
	bootOverride      func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error)
	modelPullOverride func(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource, emit func(ModelDownloadProgress)) error
}

func Factory(id string, raw map[string]any) (plugin.ScenarioPlugin, error) {
	opts, err := ParseOptions(raw)
	if err != nil {
		return nil, err
	}
	return &Plugin{
		id:   id,
		opts: opts,
		colabCli: colab.NewClient(colab.ClientConfig{
			ColabBin:        opts.ColabBin,
			ColabConfigPath: opts.ColabConfigPath,
			SSHBin:          opts.SSHBin,
			SSHHost:         opts.SSHHost,
			SSHIdentityPub:  opts.SSHIdentityPub,
			SSHIdentityKey:  opts.SSHIdentityKey,
			SessionName:     opts.SessionName,
		}),
		accounts:   colab.NewAccountStore(),
		oauth:      colab.NewOAuthFlowManager(),
		ledger:     colab.NewLedgerStore(),
		driveCfg:   colab.NewDriveConfigStore(),
		driveCache: colab.NewDriveCacheStore(),
		models:     comfyui.NewModelCatalogStore(),
		creds:      comfyui.NewCredentialsStore(),
		prefs:      NewPrefsStore(),
		instances:  make(map[string]*runningInstance),
	}, nil
}

func (p *Plugin) Manifest() plugin.PluginManifest {
	return plugin.PluginManifest{
		Name:        "ComfyUI × Colab",
		Type:        PluginType,
		Version:     protocol.ServerVersion,
		Description: "一站式 Google Colab 算力部署 ComfyUI 场景插件（多账号并发隔离账号池、全档位 GPU/TPU/CPU 参数可选、余额账本、Drive 整合包、多模型勾选、多实例并发与断网加密抢救）",
		Tags:        []string{"Colab 多账号", "Colab GPU/TPU", "ComfyUI", "Drive 整合包", "加密抢救", "多实例"},
		Actions:     []string{"generate", "run-workflow", "usage", "rescue", "drive-scan", "build-assets", "pull-models"},
	}
}

func (p *Plugin) Init(_ context.Context, host plugin.HostContext) error {
	p.host = host
	if err := p.accounts.SetDir(host.DataDir); err != nil {
		return err
	}
	if err := p.ledger.SetDir(host.DataDir); err != nil {
		return err
	}
	if err := p.driveCfg.SetDir(host.DataDir); err != nil {
		return err
	}
	if err := p.driveCache.SetDir(host.DataDir); err != nil {
		return err
	}
	if err := p.models.Init(host.DataDir, p.opts.Profiles); err != nil {
		return err
	}
	if err := p.creds.SetDir(host.DataDir); err != nil {
		return err
	}
	if err := p.prefs.SetDir(host.DataDir); err != nil {
		return err
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	p.lifecycleCtx = lifeCtx
	p.lifecycleCancel = lifeCancel
	go p.runSupervision(lifeCtx)
	return nil
}

func (p *Plugin) baseLifecycleContext() context.Context {
	if p.lifecycleCtx != nil {
		return p.lifecycleCtx
	}
	return context.Background()
}

func (p *Plugin) detachedContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(p.baseLifecycleContext(), timeout)
}

func (p *Plugin) Shutdown(ctx context.Context) error {
	err := p.Stop(ctx, "all", "server_shutdown")
	if p.lifecycleCancel != nil {
		p.lifecycleCancel()
	}
	return err
}

func (p *Plugin) UIAssets() (fs.FS, string) {
	return assets.UIFS(), "index.html"
}

func (p *Plugin) emitLog(instID, prefix, line string) {
	msg := line
	if instID != "" {
		msg = fmt.Sprintf("[%s] %s %s", instID, prefix, line)
	} else if prefix != "" {
		msg = fmt.Sprintf("%s %s", prefix, line)
	}
	log.Printf("[comfyui-colab] %s", msg)
	if p.host.Events != nil {
		p.host.Events.EmitLog(p.id, msg)
	}
}

func (p *Plugin) notifyChanged() {
	if p.host.Events != nil {
		p.host.Events.NotifyInstancesChanged()
	}
}

func (p *Plugin) sortedInstancesLocked() []*runningInstance {
	list := make([]*runningInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	return list
}

func (p *Plugin) toInstanceSummary(inst *runningInstance) protocol.InstanceSummary {
	inst.mu.Lock()
	id := inst.id
	accLabel := inst.accountLabel
	st := inst.state
	prof := inst.profile
	ver := inst.version
	hw := inst.hardware
	highMem := inst.highMem
	regionLabel := inst.regionLabel
	if regionLabel == "" {
		regionLabel = inst.region
	}
	localURL := inst.localURL
	startedAt := inst.startedAt
	lastAct := inst.lastActivityAt
	activeJobs := inst.activeJobs
	hourlyRate := inst.hourlyRate
	lastErr := inst.lastError
	inst.mu.Unlock()

	var uptimeSec, idleSec int64
	var estCost float64
	if !startedAt.IsZero() && (st == protocol.StateReady || st == protocol.StateStopping) {
		uptimeSec = int64(time.Since(startedAt).Seconds())
		if hourlyRate > 0 {
			estCost = math.Round((hourlyRate*(float64(uptimeSec)/3600.0))*1000) / 1000
		}
	}
	if !lastAct.IsZero() && st == protocol.StateReady {
		idleSec = int64(time.Since(lastAct).Seconds())
	}
	idleRem := int64(p.effectiveLocalIdleSeconds()) - idleSec
	if idleRem < 0 {
		idleRem = 0
	}

	tags := []string{}
	if accLabel != "" {
		tags = append(tags, accLabel)
	}
	if hw != "" {
		tags = append(tags, hw)
	}
	if highMem {
		tags = append(tags, "高内存")
	}
	if regionLabel != "" {
		tags = append(tags, regionLabel)
	}
	if prof != "" {
		tags = append(tags, prof)
	}
	if ver != "" {
		tags = append(tags, ver)
	}

	costVal := "计费中"
	if estCost > 0 {
		costVal = fmt.Sprintf("%.2f CU", estCost)
	} else if strings.EqualFold(hw, "CPU") {
		costVal = "0.00 CU"
	}

	return protocol.InstanceSummary{
		ID:        id,
		PluginID:  p.id,
		Title:     fmt.Sprintf("ComfyUI (%s · %s)", hw, prof),
		State:     st,
		AccessURL: localURL,
		StartedAt: startedAt,
		Tags:      tags,
		Metrics: []protocol.MetricItem{
			{Label: "已运行", Value: formatDurationShort(uptimeSec)},
			{Label: "空闲倒计时", Value: formatDurationShort(idleRem)},
			{Label: "预计消耗", Value: costVal},
			{Label: "当前任务", Value: fmt.Sprintf("%d 个", activeJobs)},
		},
		LastError: lastErr,
	}
}

type richInstanceView struct {
	ID                 string   `json:"id"`
	SessionName        string   `json:"session_name"`
	AccountID          string   `json:"account_id,omitempty"`
	AccountLabel       string   `json:"account_label,omitempty"`
	AccountEmail       string   `json:"account_email,omitempty"`
	State              string   `json:"state"`
	Profile            string   `json:"profile"`
	Version            string   `json:"version,omitempty"`
	Hardware           string   `json:"hardware"`
	HighMem            bool     `json:"high_mem,omitempty"`
	Region             string   `json:"region,omitempty"`
	RegionLabel        string   `json:"region_label,omitempty"`
	SelectedModels     []string                `json:"selected_models,omitempty"`
	ModelDownloads     []ModelDownloadProgress `json:"model_downloads,omitempty"`
	LocalURL           string                  `json:"local_url"`
	LocalPort          int      `json:"local_port"`
	TunnelAlive        bool     `json:"tunnel_alive"`
	StartedAt          string   `json:"started_at,omitempty"`
	UptimeSeconds      int64    `json:"uptime_seconds"`
	IdleSeconds        int64    `json:"idle_seconds"`
	LocalIdleLimitSec  int      `json:"local_idle_limit_seconds"`
	RemoteIdleLimitSec int      `json:"remote_idle_limit_seconds"`
	ActiveJobs         int      `json:"active_jobs"`
	HourlyRate         float64  `json:"hourly_rate"`
	EstimatedCost      float64  `json:"estimated_cost"`
	LastError          string   `json:"last_error,omitempty"`
}

func (p *Plugin) richInstances() []richInstanceView {
	p.mu.Lock()
	list := p.sortedInstancesLocked()
	p.mu.Unlock()

	out := make([]richInstanceView, 0, len(list))
	for _, inst := range list {
		inst.mu.Lock()
		var uptimeSec, idleSec int64
		var estCost float64
		if !inst.startedAt.IsZero() && (inst.state == protocol.StateReady || inst.state == protocol.StateStopping) {
			uptimeSec = int64(time.Since(inst.startedAt).Seconds())
			if inst.hourlyRate > 0 {
				estCost = math.Round((inst.hourlyRate*(float64(uptimeSec)/3600.0))*1000) / 1000
			}
		}
		if !inst.lastActivityAt.IsZero() && inst.state == protocol.StateReady {
			idleSec = int64(time.Since(inst.lastActivityAt).Seconds())
		}
		startedStr := ""
		if !inst.startedAt.IsZero() {
			startedStr = inst.startedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, richInstanceView{
			ID:                 inst.id,
			SessionName:        inst.sessionName,
			AccountID:          inst.accountID,
			AccountLabel:       inst.accountLabel,
			AccountEmail:       inst.accountEmail,
			State:              inst.state,
			Profile:            inst.profile,
			Version:            inst.version,
			Hardware:           inst.hardware,
			HighMem:            inst.highMem,
			Region:             inst.region,
			RegionLabel:        inst.regionLabel,
			SelectedModels:     append([]string(nil), inst.selectedModels...),
			ModelDownloads:     snapshotDownloadsLocked(inst),
			LocalURL:           inst.localURL,
			LocalPort:          inst.localPort,
			TunnelAlive:        inst.tunnelAlive,
			StartedAt:          startedStr,
			UptimeSeconds:      uptimeSec,
			IdleSeconds:        idleSec,
			LocalIdleLimitSec:  p.effectiveLocalIdleSeconds(),
			RemoteIdleLimitSec: p.effectiveRemoteIdleSeconds(),
			ActiveJobs:         inst.activeJobs,
			HourlyRate:         inst.hourlyRate,
			EstimatedCost:      estCost,
			LastError:          inst.lastError,
		})
		inst.mu.Unlock()
	}
	return out
}

func (p *Plugin) Instances() []protocol.InstanceSummary {
	p.mu.Lock()
	list := p.sortedInstancesLocked()
	p.mu.Unlock()
	out := make([]protocol.InstanceSummary, 0, len(list))
	for _, inst := range list {
		out = append(out, p.toInstanceSummary(inst))
	}
	return out
}

func (p *Plugin) resolveProfile(name string) (string, comfyui.ProfileOptions, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		target = p.opts.DefaultProfile
	}
	prof, ok := p.opts.Profiles[target]
	if !ok {
		return "", comfyui.ProfileOptions{}, fmt.Errorf("unknown profile %q", target)
	}
	return target, prof, nil
}

type accountView struct {
	colab.AccountMeta
	ActiveInstances int `json:"active_instances"`
}

func (p *Plugin) accountViews() []accountView {
	metas := p.accounts.List()
	counts := map[string]int{}
	p.mu.Lock()
	for _, inst := range p.instances {
		inst.mu.Lock()
		if inst.state != protocol.StateStopped && inst.accountID != "" {
			counts[inst.accountID]++
		}
		inst.mu.Unlock()
	}
	p.mu.Unlock()

	views := make([]accountView, 0, len(metas))
	for _, m := range metas {
		views = append(views, accountView{
			AccountMeta:     m,
			ActiveInstances: counts[m.ID],
		})
	}
	return views
}

func (p *Plugin) activeInstancesForAccount(accountID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, inst := range p.instances {
		inst.mu.Lock()
		if inst.state != protocol.StateStopped && inst.accountID == accountID {
			n++
		}
		inst.mu.Unlock()
	}
	return n
}

func (p *Plugin) overviewUsage() *colab.UsageInfo {
	if p.accounts.Count() == 0 {
		return p.ledger.LastUsage()
	}
	totBal, hasBal, totRate, hasRate := p.accounts.AggregateUsage()
	if !hasBal && !hasRate {
		return p.ledger.LastUsage()
	}
	activeTotal := 0
	latestChecked := ""
	for _, a := range p.accounts.List() {
		if a.LastUsage != nil {
			activeTotal += a.LastUsage.ActiveCount
			if a.LastUsage.CheckedAt > latestChecked {
				latestChecked = a.LastUsage.CheckedAt
			}
		}
	}
	return &colab.UsageInfo{
		Balance:     totBal,
		HasBalance:  hasBal,
		HourlyRate:  totRate,
		HasRate:     hasRate,
		ActiveCount: activeTotal,
		CheckedAt:   latestChecked,
	}
}

func (p *Plugin) effectiveDriveRoot() string {
	return p.driveCfg.EffectiveDriveRoot(p.opts.DriveRoot)
}

func (p *Plugin) resolveDriveOAuth() (*rescue.DriveOAuth, error) {
	if o := p.driveCfg.DriveOAuth(); o != nil {
		return o, nil
	}
	if strings.TrimSpace(p.opts.RcloneConfig) != "" && strings.TrimSpace(p.opts.DriveRemote) != "" {
		return rescue.ExtractDriveOAuth(p.opts.RcloneConfig, p.opts.DriveRemote)
	}
	return nil, nil
}

func (p *Plugin) resolveRescueCrypt() (*rescue.CryptInfo, error) {
	if c := p.driveCfg.RescueCrypt(); c != nil {
		return c, nil
	}
	if strings.TrimSpace(p.opts.RcloneConfig) != "" && strings.TrimSpace(p.opts.RescueRemote) != "" {
		return rescue.ExtractRescueCrypt(p.opts.RcloneConfig, p.opts.RescueRemote)
	}
	return nil, nil
}

func (p *Plugin) applyPortableSSH(cli *colab.Client) *colab.Client {
	if cli == nil {
		return nil
	}
	if strings.TrimSpace(p.opts.SSHIdentityKey) != "" || strings.TrimSpace(p.opts.SSHIdentityPub) != "" {
		return cli
	}
	if keyPath, pubPath, _, err := p.driveCfg.EnsurePortableSSHKey(); err == nil {
		return cli.WithSSHIdentity(keyPath, pubPath)
	}
	return cli
}

func (p *Plugin) driveConfigStatus() colab.DriveConfigStatus {
	hostHasDrive := strings.TrimSpace(p.opts.RcloneConfig) != "" && strings.TrimSpace(p.opts.DriveRemote) != ""
	hostHasRescue := strings.TrimSpace(p.opts.RcloneConfig) != "" && strings.TrimSpace(p.opts.RescueRemote) != ""
	hostHasSSH := strings.TrimSpace(p.opts.SSHIdentityKey) != "" && strings.TrimSpace(p.opts.SSHIdentityPub) != ""
	return p.driveCfg.Status(p.opts.DriveRoot, hostHasDrive, hostHasRescue, hostHasSSH)
}

func (p *Plugin) runDriveScan(ctx context.Context) (colab.DriveScanSnapshot, error) {
	oauth, err := p.resolveDriveOAuth()
	if err != nil {
		return colab.DriveScanSnapshot{}, err
	}
	snap, err := colab.ScanGoogleDriveWithOAuth(ctx, oauth, p.effectiveDriveRoot())
	if err != nil {
		return colab.DriveScanSnapshot{}, err
	}
	p.driveCache.Save(snap)
	return snap, nil
}

func (p *Plugin) runEncryptedRescue(ctx context.Context) (map[string]any, error) {
	rescueInfo, err := p.resolveRescueCrypt()
	if err != nil {
		return nil, fmt.Errorf("read rescue crypt config: %w", err)
	}
	oauth, err := p.resolveDriveOAuth()
	if err != nil {
		return nil, fmt.Errorf("read drive oauth config: %w", err)
	}
	return colab.PullEncryptedRescueWithOAuth(ctx, oauth, rescueInfo, filepath.Join(p.host.GlobalDataDir, "rescued"))
}

func (p *Plugin) resolveColabClient(accountID string) (*colab.Client, colab.AccountMeta, bool, error) {
	reqID := strings.TrimSpace(accountID)
	if strings.EqualFold(reqID, "system") {
		return p.colabCli, colab.AccountMeta{ID: "system", Label: "系统默认 CLI"}, false, nil
	}
	if reqID == "" && p.accounts.Count() == 0 {
		return p.colabCli, colab.AccountMeta{ID: "system", Label: "系统默认 CLI"}, false, nil
	}
	meta, rt, err := p.accounts.ResolveRuntime(reqID)
	if err != nil {
		return nil, colab.AccountMeta{}, false, err
	}
	return p.colabCli.WithIsolatedADC(rt.CredentialsPath, rt.SessionsPath), meta, true, nil
}

func (p *Plugin) refreshAccountUsage(ctx context.Context, accountID string) (colab.UsageInfo, error) {
	cli, meta, isPool, err := p.resolveColabClient(accountID)
	if err != nil {
		return colab.UsageInfo{}, err
	}
	info, uErr := cli.Usage(ctx)
	if isPool {
		if uErr != nil {
			_ = p.accounts.SaveUsage(meta.ID, info, uErr.Error())
			return info, uErr
		}
		_ = p.accounts.SaveUsage(meta.ID, info, "")
		if agg := p.overviewUsage(); agg != nil {
			p.ledger.SaveUsage(*agg)
		}
		return info, nil
	}
	if uErr != nil {
		return info, uErr
	}
	p.ledger.SaveUsage(info)
	return info, nil
}

func (p *Plugin) refreshAllUsage(ctx context.Context) (colab.UsageInfo, map[string]string, error) {
	metas := p.accounts.List()
	if len(metas) == 0 {
		info, err := p.refreshAccountUsage(ctx, "system")
		return info, nil, err
	}
	var wg sync.WaitGroup
	var errMu sync.Mutex
	errs := map[string]string{}
	successes := 0
	for _, m := range metas {
		meta := m
		wg.Add(1)
		go func() {
			defer wg.Done()
			aCtx, cancel := context.WithTimeout(ctx, protocol.ShortControlTimeout)
			defer cancel()
			_, err := p.refreshAccountUsage(aCtx, meta.ID)
			errMu.Lock()
			if err != nil {
				errs[meta.ID] = err.Error()
			} else {
				successes++
			}
			errMu.Unlock()
		}()
	}
	wg.Wait()
	var agg colab.UsageInfo
	if u := p.overviewUsage(); u != nil {
		agg = *u
		p.ledger.SaveUsage(agg)
	}
	if successes == 0 && len(errs) > 0 {
		for _, msg := range errs {
			return agg, errs, fmt.Errorf("全部账号刷新失败：%s", msg)
		}
	}
	return agg, errs, nil
}

func (p *Plugin) refreshUsage(ctx context.Context) (colab.UsageInfo, error) {
	info, _, err := p.refreshAllUsage(ctx)
	return info, err
}

// StartAsync validates parameters, registers the instance in "starting" state,
// and launches cloud provisioning/bootstrap on the plugin's independent lifecycle context
// so frontend navigation, page reload, or HTTP disconnect NEVER aborts an in-progress boot.
func (p *Plugin) StartAsync(req protocol.StartRequest) (protocol.InstanceSummary, error) {
	sum, _, _, err := p.beginStart(req)
	return sum, err
}

func (p *Plugin) Start(ctx context.Context, req protocol.StartRequest) (protocol.InstanceSummary, error) {
	sum, inst, waitCh, err := p.beginStart(req)
	if err != nil {
		return protocol.InstanceSummary{}, err
	}
	if waitCh == nil || inst == nil {
		return sum, nil
	}
	select {
	case <-ctx.Done():
		return protocol.InstanceSummary{}, ctx.Err()
	case <-waitCh:
		inst.mu.Lock()
		sErr := inst.startErr
		inst.mu.Unlock()
		if sErr != nil {
			return protocol.InstanceSummary{}, sErr
		}
		return p.toInstanceSummary(inst), nil
	}
}

func (p *Plugin) beginStart(req protocol.StartRequest) (protocol.InstanceSummary, *runningInstance, <-chan struct{}, error) {
	var params StartParams
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &params)
	}
	profName, profCfg, err := p.resolveProfile(params.Profile)
	if err != nil {
		return protocol.InstanceSummary{}, nil, nil, err
	}
	hw := strings.TrimSpace(params.Hardware)
	if hw == "" {
		hw = p.opts.DefaultHardware
	}
	spec, ok := colab.LookupHardware(hw)
	if !ok {
		return protocol.InstanceSummary{}, nil, nil, fmt.Errorf("unsupported Colab accelerator %q", hw)
	}
	hw = spec.ID
	highMem := params.HighMem && spec.SupportsHighMem

	_, accMeta, _, err := p.resolveColabClient(params.AccountID)
	if err != nil {
		return protocol.InstanceSummary{}, nil, nil, err
	}

	p.mu.Lock()
	instID := p.resolveStartInstanceIDLocked(req.InstanceID, accMeta.ID, profName, hw, highMem)

	inst, exists := p.instances[instID]
	if exists {
		inst.mu.Lock()
		if inst.state == protocol.StateReady {
			inst.lastActivityAt = time.Now()
			localURL := inst.localURL
			inst.mu.Unlock()
			p.mu.Unlock()
			probeCtx, probeCancel := context.WithTimeout(p.baseLifecycleContext(), protocol.ProbeTimeout)
			healthy := comfyui.NewClient(localURL).Healthy(probeCtx)
			probeCancel()
			if healthy {
				return p.toInstanceSummary(inst), inst, nil, nil
			}
			_ = p.Stop(context.Background(), instID, "unhealthy_before_reuse")
			return p.beginStart(req)
		}
		if inst.state == protocol.StateStarting && inst.startWaitCh != nil {
			ch := inst.startWaitCh
			inst.mu.Unlock()
			p.mu.Unlock()
			return p.toInstanceSummary(inst), inst, ch, nil
		}
		inst.mu.Unlock()
	}

	port, agentPort, pErr := p.allocateInstancePortsLocked(params.LocalPort)
	if pErr != nil {
		p.mu.Unlock()
		return protocol.InstanceSummary{}, nil, nil, pErr
	}
	localURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	agentURL := fmt.Sprintf("http://127.0.0.1:%d", agentPort)
	agentToken := generateModelAgentToken()

	sessionName := p.opts.SessionName
	if instID != "primary" {
		sessionName = sanitizeSessionName(p.opts.SessionName + "-" + instID)
	}

	initialModels, _, resolvedNames := p.models.ResolveBundlesAndModels(profCfg, params.SelectedBundles, params.SelectedModels)

	waitCh := make(chan struct{})
	bootCtx, bootCancel := context.WithCancel(p.baseLifecycleContext())
	rtCtx, rtCancel := context.WithCancel(p.baseLifecycleContext())
	inst = &runningInstance{
		id:             instID,
		sessionName:    sessionName,
		accountID:      accMeta.ID,
		accountLabel:   accMeta.Label,
		accountEmail:   accMeta.Email,
		state:          protocol.StateStarting,
		profile:        profName,
		version:        strings.TrimSpace(params.Version),
		hardware:       hw,
		highMem:        highMem,
		selectedModels: append([]string(nil), resolvedNames...),
		localURL:       localURL,
		localPort:      port,
		agentPort:      agentPort,
		agentURL:       agentURL,
		agentToken:     agentToken,
		bootCancel:     bootCancel,
		runtimeCtx:     rtCtx,
		runtimeCancel:  rtCancel,
		startWaitCh:    waitCh,
		downloads:      make(map[string]*ModelDownloadProgress),
		syncedKeys:     make(map[string]struct{}),
	}
	p.instances[instID] = inst
	p.mu.Unlock()

	p.notifyChanged()

	go p.finishBootAsync(bootCtx, bootCancel, inst, accMeta, profName, profCfg, params, resolvedNames, initialModels)
	return p.toInstanceSummary(inst), inst, waitCh, nil
}

func (p *Plugin) resolveStartInstanceIDLocked(requestedID, accountID, profName, hw string, highMem bool) string {
	if id := strings.TrimSpace(requestedID); id != "" {
		return id
	}
	for _, existing := range p.sortedInstancesLocked() {
		existing.mu.Lock()
		same := (existing.state == protocol.StateReady || existing.state == protocol.StateStarting) &&
			existing.accountID == accountID &&
			existing.profile == profName && strings.EqualFold(existing.hardware, hw) && existing.highMem == highMem
		existing.mu.Unlock()
		if same {
			return existing.id
		}
	}
	if len(p.instances) == 0 {
		return "primary"
	}
	p.nextSeq++
	return fmt.Sprintf("inst-%d", p.nextSeq+1)
}

func (p *Plugin) allocateInstancePortsLocked(requestedLocalPort int) (int, int, error) {
	used := make(map[int]bool, len(p.instances)*2)
	for _, existing := range p.instances {
		existing.mu.Lock()
		if existing.localPort > 0 {
			used[existing.localPort] = true
		}
		if existing.agentPort > 0 {
			used[existing.agentPort] = true
		}
		existing.mu.Unlock()
	}

	pickPort := func(preferred int) (int, error) {
		for offset := 0; offset < 50; offset++ {
			cand := preferred + offset
			if used[cand] {
				continue
			}
			if p.host.AllocatePort != nil {
				allocated, err := p.host.AllocatePort(cand)
				if err == nil && allocated > 0 && !used[allocated] {
					used[allocated] = true
					return allocated, nil
				}
			} else {
				used[cand] = true
				return cand, nil
			}
		}
		ephemeral, err := allocateEphemeralLoopbackPort()
		if err != nil {
			return 0, err
		}
		used[ephemeral] = true
		return ephemeral, nil
	}

	preferred := requestedLocalPort
	if preferred <= 0 {
		preferred = p.opts.DefaultLocalPort
	}
	port, err := pickPort(preferred)
	if err != nil {
		return 0, 0, err
	}
	agentPort, err := pickPort(port + 1000)
	if err != nil {
		return 0, 0, err
	}
	return port, agentPort, nil
}

func (p *Plugin) finishBootAsync(
	bootCtx context.Context,
	bootCancel context.CancelFunc,
	inst *runningInstance,
	accMeta colab.AccountMeta,
	profName string,
	profCfg comfyui.ProfileOptions,
	params StartParams,
	resolvedNames []string,
	initialModels []comfyui.ModelSource,
) {
	defer bootCancel()

	bootFn := p.bootInstance
	if p.bootOverride != nil {
		bootFn = p.bootOverride
	}
	actualSess, startBal, rate, bootErr := bootFn(bootCtx, inst, profName, profCfg, params)

	inst.mu.Lock()
	wasStopped := inst.stopRequested
	inst.bootCancel = nil
	if wasStopped && bootErr == nil {
		bootErr = fmt.Errorf("instance stopped during startup")
	}
	inst.startErr = bootErr
	if bootErr != nil {
		inst.state = protocol.StateStopped
		inst.lastError = bootErr.Error()
	} else {
		now := time.Now()
		inst.state = protocol.StateReady
		inst.sessionName = actualSess
		inst.startedAt = now
		inst.lastActivityAt = now
		inst.startBalance = startBal
		inst.hourlyRate = rate
		inst.lastError = ""
	}
	waitCh := inst.startWaitCh
	inst.startWaitCh = nil
	localURL := inst.localURL
	instID := inst.id
	hw := inst.hardware
	highMem := inst.highMem
	region := inst.region
	regionLabel := inst.regionLabel
	startedAt := inst.startedAt
	inst.mu.Unlock()

	if waitCh != nil {
		close(waitCh)
	}

	if bootErr != nil {
		p.mu.Lock()
		if cur, ok := p.instances[instID]; ok && cur == inst {
			delete(p.instances, instID)
		}
		p.mu.Unlock()
		if !wasStopped {
			p.emitLog(instID, "[error]", fmt.Sprintf("instance startup failed: %v", bootErr))
			p.ledger.RecordFailedWithAccount(instID, actualSess, accMeta.ID, accMeta.Label, accMeta.Email, profName, hw, bootErr.Error())
			if p.host.Events != nil {
				p.host.Events.EmitEvent("instance.start_failed", map[string]any{
					"plugin_id":   p.id,
					"instance_id": instID,
					"error":       bootErr.Error(),
				})
			}
		}
		p.notifyChanged()
		return
	}

	p.ledger.RecordStarted(colab.LedgerRecord{
		InstanceID:     instID,
		SessionName:    actualSess,
		AccountID:      accMeta.ID,
		AccountLabel:   accMeta.Label,
		AccountEmail:   accMeta.Email,
		Profile:        profName,
		Hardware:       hw,
		HighMem:        highMem,
		Region:         region,
		RegionLabel:    regionLabel,
		LocalURL:       localURL,
		SelectedModels: append([]string(nil), resolvedNames...),
		StartedAt:      startedAt.UTC().Format(time.RFC3339),
		StartBalance:   startBal,
		HourlyRate:     ptrIfPos(rate),
	})
	p.notifyChanged()

	// Decoupled background model pull: launch selected model downloads AFTER ComfyUI is already ready.
	if !params.SkipAssets && len(initialModels) > 0 {
		if _, err := p.EnqueueModelDownloads(instID, initialModels); err != nil {
			p.emitLog(instID, "[models]", fmt.Sprintf("enqueue initial model downloads failed: %v", err))
		}
	}
}

func (p *Plugin) bootInstance(
	ctx context.Context,
	inst *runningInstance,
	profName string,
	profCfg comfyui.ProfileOptions,
	params StartParams,
) (string, *float64, float64, error) {
	bootCtx, cancel := context.WithTimeout(ctx, protocol.BootstrapTimeout)
	defer cancel()

	instCli, accMeta, _, err := p.resolveColabClient(inst.accountID)
	if err != nil {
		return "", nil, 0, err
	}

	var startBal *float64
	uCtx, uCancel := context.WithTimeout(bootCtx, 8*time.Second)
	if info, uErr := p.refreshAccountUsage(uCtx, inst.accountID); uErr == nil && info.HasBalance {
		val := info.Balance
		startBal = &val
	}
	uCancel()

	p.emitLog(inst.id, "[colab]", fmt.Sprintf("provisioning %s (account=%s, high_mem=%v, profile=%s) at %s", inst.hardware, accMeta.Label, inst.highMem, profName, inst.localURL))
	session, hwSpec, err := instCli.Provision(bootCtx, inst.sessionName, inst.hardware, inst.highMem, func(prefix, line string) {
		p.emitLog(inst.id, prefix, line)
	})
	if err != nil {
		return "", startBal, 0, err
	}

	if region, regionLabel := instCli.ReadSessionRegion(session); region != "" {
		inst.mu.Lock()
		inst.region = region
		inst.regionLabel = regionLabel
		inst.mu.Unlock()
		p.emitLog(inst.id, "[colab]", fmt.Sprintf("allocated datacenter region: %s", regionLabel))
		p.notifyChanged()
	}

	cleanupOnFail := true
	defer func() {
		if cleanupOnFail {
			p.stopTunnel(inst)
			sCtx, sCancel := context.WithTimeout(context.Background(), protocol.ShortControlTimeout)
			defer sCancel()
			_ = instCli.Stop(sCtx, session)
		}
	}()

	driveOAuth, err := p.resolveDriveOAuth()
	if err != nil {
		return session, startBal, 0, fmt.Errorf("extract drive oauth failed: %w", err)
	}
	rescueInfo, err := p.resolveRescueCrypt()
	if err != nil {
		return session, startBal, 0, fmt.Errorf("extract rescue crypt failed: %w", err)
	}

	_, activeCkpt, _ := p.models.ResolveBundlesAndModels(profCfg, params.SelectedBundles, params.SelectedModels)
	bootCfg := map[string]any{
		"drive_root":           p.effectiveDriveRoot(),
		"profile":              profName,
		"version":              strings.TrimSpace(params.Version),
		"skip_models":          params.SkipAssets,
		"remote_idle_seconds":  p.effectiveRemoteIdleSeconds(),
		"remote_grace_seconds": p.opts.RemoteGraceSeconds,
		"hard_max_seconds":     p.opts.HardMaxSeconds,
		"watchdog_code":        instCli.WatchdogScript(),
		"model_agent_code":     comfyui.ModelAgentScript(),
		"model_agent_token":    inst.agentToken,
		"model_agent_port":     remoteModelAgentPort,
	}
	if uiWFs := comfyui.LoadUIWorkflowsFromDir(p.host.WorkflowsDir, activeCkpt); len(uiWFs) > 0 {
		bootCfg["ui_workflows"] = uiWFs
	}
	if driveOAuth != nil {
		bootCfg["drive_oauth"] = driveOAuth
	}
	if rescueInfo != nil {
		bootCfg["rescue_drive_dir"] = rescueInfo.RemotePath
		bootCfg["rescue_key_b64"] = rescueInfo.KeyB64
	}
	rawCfg, err := json.MarshalIndent(bootCfg, "", "  ")
	if err != nil {
		return session, startBal, 0, err
	}

	if err := instCli.Upload(bootCtx, session, []colab.UploadItem{
		{RemotePath: "/tmp/gateway_boot.json", Content: string(rawCfg)},
	}); err != nil {
		return session, startBal, 0, err
	}

	envMap := map[string]string{}
	if hf, hfSrc := p.creds.ResolveHFToken(); hf != "" {
		envMap["HF_TOKEN"] = hf
		p.emitLog(inst.id, "[boot]", fmt.Sprintf("HuggingFace token ready (source=%s)", hfSrc))
	}
	if _, err := instCli.Exec(bootCtx, session, comfyui.BootstrapScript(), 600, envMap, "[bootstrap]", func(prefix, line string) {
		p.emitLog(inst.id, prefix, line)
	}); err != nil {
		return session, startBal, 0, err
	}

	instCli = p.applyPortableSSH(instCli)
	spec := instCli.BuildTunnelSpecWithForwards(
		session,
		inst.localURL,
		p.opts.RemotePort,
		colab.PortForward{
			LocalAddr:  fmt.Sprintf("127.0.0.1:%d", inst.agentPort),
			RemotePort: remoteModelAgentPort,
		},
	)
	p.startTunnel(inst, spec)

	client := comfyui.NewClient(spec.LocalURL)
	deadline := time.Now().Add(protocol.TunnelReadyTimeout)
	for time.Now().Before(deadline) {
		if client.Healthy(bootCtx) && p.checkModelAgentHealth(bootCtx, inst.agentURL, inst.agentToken) {
			cleanupOnFail = false
			rate := hwSpec.EstCUPerHour
			rCtx, rCancel := context.WithTimeout(context.Background(), 6*time.Second)
			if info, uErr := p.refreshAccountUsage(rCtx, inst.accountID); uErr == nil && info.HasRate && info.HourlyRate > 0 {
				rate = info.HourlyRate
			}
			rCancel()
			p.emitLog(inst.id, "[ready]", fmt.Sprintf("ComfyUI ready at %s + SSH model agent ready at %s (%s · %s · %s)", spec.LocalURL, inst.agentURL, accMeta.Label, hwSpec.DisplayName, hwSpec.VRAM))
			return session, startBal, rate, nil
		}
		select {
		case <-bootCtx.Done():
			return session, startBal, 0, bootCtx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return session, startBal, 0, fmt.Errorf("ComfyUI/model-agent started remotely but %s did not become healthy in time", spec.LocalURL)
}

func (p *Plugin) Stop(ctx context.Context, instanceID, reason string) error {
	p.mu.Lock()
	var targets []*runningInstance
	id := strings.TrimSpace(instanceID)
	if id == "" || strings.EqualFold(id, "all") {
		targets = p.sortedInstancesLocked()
	} else if inst, ok := p.instances[id]; ok {
		targets = []*runningInstance{inst}
	}
	p.mu.Unlock()

	if len(targets) == 0 {
		return nil
	}
	var firstErr error
	for _, inst := range targets {
		if err := p.stopOneInstance(ctx, inst, reason); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p *Plugin) stopOneInstance(_ context.Context, inst *runningInstance, reason string) error {
	inst.mu.Lock()
	if inst.state == protocol.StateStopped {
		inst.mu.Unlock()
		return nil
	}
	wasStarting := inst.state == protocol.StateStarting
	inst.stopRequested = true
	inst.state = protocol.StateStopping
	bootCancel := inst.bootCancel
	rtCancel := inst.runtimeCancel
	inst.runtimeCancel = nil
	waitCh := inst.startWaitCh
	accountID := inst.accountID
	sessionName := inst.sessionName
	startedAt := inst.startedAt
	startBal := inst.startBalance
	rate := inst.hourlyRate
	inst.mu.Unlock()

	if rtCancel != nil {
		rtCancel()
	}

	p.emitLog(inst.id, "[stop]", fmt.Sprintf("stopping instance (reason=%s)", reason))
	p.notifyChanged()

	if wasStarting && bootCancel != nil {
		bootCancel()
		if waitCh != nil {
			select {
			case <-waitCh:
			case <-time.After(5 * time.Second):
			}
		}
		p.stopTunnel(inst)
		p.mu.Lock()
		if cur, ok := p.instances[inst.id]; ok && cur == inst {
			delete(p.instances, inst.id)
		}
		p.mu.Unlock()
		p.notifyChanged()
		return nil
	}

	if p.prefs.AutoSyncOutputs() {
		sCtx, sCancel := context.WithTimeout(context.Background(), protocol.PreStopSyncTimeout)
		if n := p.syncOneOutputs(sCtx, inst); n > 0 {
			p.emitLog(inst.id, "[sync]", fmt.Sprintf("final pre-stop sweep saved %d file(s)", n))
		}
		sCancel()
	} else {
		p.emitLog(inst.id, "[sync]", "auto-sync disabled; skipping pre-stop output sweep")
	}

	p.stopTunnel(inst)

	instCli, _, _, rErr := p.resolveColabClient(accountID)
	if rErr != nil || instCli == nil {
		instCli = p.colabCli
	}
	// Always detach cloud VM release from any incoming HTTP request context so closing/navigating away never leaves a billing orphan.
	stopCtx, cancel := context.WithTimeout(context.Background(), protocol.ShortControlTimeout)
	stopErr := instCli.Stop(stopCtx, sessionName)
	cancel()

	var endBal *float64
	var actualCost *float64
	uCtx, uCancel := context.WithTimeout(context.Background(), 8*time.Second)
	if info, uErr := p.refreshAccountUsage(uCtx, accountID); uErr == nil && info.HasBalance {
		val := info.Balance
		endBal = &val
		if startBal != nil {
			diff := math.Max(0, math.Round((*startBal-val)*1000)/1000)
			actualCost = &diff
		}
	}
	uCancel()

	endedAt := time.Now()
	var durSec int64
	var estCost float64
	if !startedAt.IsZero() {
		durSec = int64(endedAt.Sub(startedAt).Seconds())
		if rate > 0 {
			estCost = math.Round((rate*(float64(durSec)/3600.0))*1000) / 1000
		}
	}

	inst.mu.Lock()
	inst.state = protocol.StateStopped
	if stopErr != nil {
		inst.lastError = stopErr.Error()
	}
	inst.mu.Unlock()

	p.mu.Lock()
	delete(p.instances, inst.id)
	p.mu.Unlock()

	p.ledger.RecordStopped(inst.id, endedAt.UTC().Format(time.RFC3339), durSec, endBal, estCost, actualCost, reason)
	p.notifyChanged()
	return stopErr
}

func (p *Plugin) Invoke(ctx context.Context, action string, req protocol.ActionRequest) (protocol.ActionResponse, error) {
	start := time.Now()
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "usage":
		info, err := p.refreshUsage(ctx)
		if err != nil {
			return protocol.ActionResponse{}, err
		}
		b, _ := json.Marshal(info)
		return protocol.ActionResponse{PluginID: p.id, Action: "usage", DurationMs: time.Since(start).Milliseconds(), Data: b}, nil
	case "drive-scan":
		snap, err := p.runDriveScan(ctx)
		if err != nil {
			return protocol.ActionResponse{}, err
		}
		b, _ := json.Marshal(snap)
		return protocol.ActionResponse{PluginID: p.id, Action: "drive-scan", DurationMs: time.Since(start).Milliseconds(), Data: b}, nil
	case "rescue":
		res, err := p.runEncryptedRescue(ctx)
		if err != nil {
			return protocol.ActionResponse{}, err
		}
		b, _ := json.Marshal(res)
		return protocol.ActionResponse{PluginID: p.id, Action: "rescue", DurationMs: time.Since(start).Milliseconds(), Data: b}, nil
	case "build-assets":
		var bp BuildAssetsParams
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &bp); err != nil {
				return protocol.ActionResponse{}, err
			}
		}
		out, err := p.runBuildAssets(ctx, bp)
		if err != nil {
			return protocol.ActionResponse{}, err
		}
		b, _ := json.Marshal(map[string]any{"status": "ok", "output": out})
		return protocol.ActionResponse{PluginID: p.id, Action: "build-assets", DurationMs: time.Since(start).Milliseconds(), Data: b}, nil
	case "pull-models":
		return p.runPullModelsAction(req, start)
	case "generate", "run-workflow":
		return p.runGenerateAction(ctx, action, req, start)
	default:
		return protocol.ActionResponse{}, fmt.Errorf("unsupported action %q", action)
	}
}

func (p *Plugin) runGenerateAction(ctx context.Context, action string, req protocol.ActionRequest, started time.Time) (protocol.ActionResponse, error) {
	var gp comfyui.GenerateParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &gp); err != nil {
			return protocol.ActionResponse{}, fmt.Errorf("decode %s params: %w", action, err)
		}
	}
	instSum, err := p.Start(ctx, protocol.StartRequest{InstanceID: req.InstanceID})
	if err != nil {
		return protocol.ActionResponse{}, err
	}

	p.mu.Lock()
	inst := p.instances[instSum.ID]
	p.mu.Unlock()
	if inst == nil {
		return protocol.ActionResponse{}, fmt.Errorf("instance %q unavailable", instSum.ID)
	}

	inst.mu.Lock()
	inst.activeJobs++
	inst.lastActivityAt = time.Now()
	localURL := inst.localURL
	profName := inst.profile
	sessionName := inst.sessionName
	instAccountID := inst.accountID
	inst.mu.Unlock()
	defer func() {
		inst.mu.Lock()
		inst.activeJobs--
		inst.lastActivityAt = time.Now()
		inst.mu.Unlock()
	}()

	_, profCfg, _ := p.resolveProfile(profName)
	client := comfyui.NewClient(localURL)

	wf, err := p.buildGenerateWorkflow(ctx, action, gp, profCfg, client)
	if err != nil {
		return protocol.ActionResponse{}, err
	}

	promptID, err := client.SubmitPrompt(ctx, wf)
	if err != nil {
		return protocol.ActionResponse{}, err
	}
	files, err := client.WaitForOutputs(ctx, promptID)
	if err != nil {
		return protocol.ActionResponse{}, err
	}

	var artifacts []protocol.ArtifactInfo
	for _, f := range files {
		key := promptID + ":" + f.Subfolder + "/" + f.Filename
		art, dErr := client.DownloadOutput(ctx, key, f, p.host.OutputDir)
		if dErr != nil {
			return protocol.ActionResponse{}, fmt.Errorf("download output %s failed: %w", f.Filename, dErr)
		}
		inst.syncMu.Lock()
		inst.syncedKeys[key] = struct{}{}
		inst.syncMu.Unlock()
		artifacts = append(artifacts, protocol.ArtifactInfo{
			Filename:   art.Filename,
			LocalPath:  art.LocalPath,
			DownloadEP: art.DownloadEP,
			SizeBytes:  art.SizeBytes,
		})
		if !gp.KeepRemoteCopy {
			remoteRel := path.Clean(path.Join(f.Subfolder, f.Filename))
			if !strings.HasPrefix(remoteRel, "..") {
				rmCli, _, _, rErr := p.resolveColabClient(instAccountID)
				if rErr != nil || rmCli == nil {
					rmCli = p.colabCli
				}
				rmCtx, rmCancel := context.WithTimeout(context.Background(), protocol.ShortControlTimeout)
				_ = rmCli.DeleteRemoteFile(rmCtx, sessionName, "/content/ComfyUI/output/"+remoteRel)
				rmCancel()
			}
		}
	}

	data, _ := json.Marshal(map[string]any{"prompt_id": promptID})
	return protocol.ActionResponse{
		PluginID:   p.id,
		InstanceID: instSum.ID,
		Action:     action,
		DurationMs: time.Since(started).Milliseconds(),
		Data:       data,
		Artifacts:  artifacts,
	}, nil
}

func (p *Plugin) runBuildAssets(_ context.Context, req BuildAssetsParams) (string, error) {
	buildCtx, cancel := p.detachedContext(protocol.BuildAssetsTimeout)
	defer cancel()

	profName, _, err := p.resolveProfile(req.Profile)
	if err != nil {
		return "", err
	}
	driveOAuth, err := p.resolveDriveOAuth()
	if err != nil {
		return "", fmt.Errorf("extract drive oauth failed: %w", err)
	}
	if driveOAuth == nil {
		return "", fmt.Errorf("未配置 Google Drive 凭证，请先在「模型与网盘 → Google Drive 整合包」中一键导入或手动配置")
	}
	keep := req.KeepVersions
	if keep <= 0 {
		keep = p.opts.KeepVersions
	}
	modelSubdir, err := comfyui.NormalizeSubdir(req.ModelSubdir)
	if err != nil {
		return "", err
	}
	workflowsMap, err := collectBuildWorkflows(req.Workflows, req.WorkflowFiles)
	if err != nil {
		return "", err
	}
	cfgPayload := map[string]any{
		"drive_root":        p.effectiveDriveRoot(),
		"profile":           profName,
		"version":           strings.TrimSpace(req.Version),
		"pack_env":          req.PackEnv,
		"incremental":       req.Incremental,
		"custom_nodes":      req.CustomNodes,
		"workflows":         workflowsMap,
		"replace_workflows": req.ReplaceWorkflows,
		"keep_versions":     keep,
		"skip_smoke_check":  req.SkipSmokeCheck,
		"model_url":         strings.TrimSpace(req.ModelURL),
		"model_filename":    strings.TrimSpace(req.ModelFilename),
		"model_subdir":      modelSubdir,
		"drive_oauth":       driveOAuth,
	}
	rawCfg, err := json.MarshalIndent(cfgPayload, "", "  ")
	if err != nil {
		return "", err
	}
	hw := strings.TrimSpace(req.Hardware)
	if hw == "" {
		hw = "CPU"
	}
	buildCli, _, _, err := p.resolveColabClient(req.AccountID)
	if err != nil {
		return "", err
	}
	session, _, err := buildCli.Provision(buildCtx, p.opts.SessionName+"-build", hw, req.HighMem, func(prefix, line string) {
		p.emitLog("build", prefix, line)
	})
	if err != nil {
		return "", err
	}
	defer func() {
		sCtx, sCancel := context.WithTimeout(context.Background(), protocol.ShortControlTimeout)
		defer sCancel()
		_ = buildCli.Stop(sCtx, session)
	}()

	if err := buildCli.Upload(buildCtx, session, []colab.UploadItem{
		{RemotePath: "/tmp/build_assets_cfg.json", Content: string(rawCfg)},
	}); err != nil {
		return "", err
	}
	buildEnv := map[string]string{}
	if hf, _ := p.creds.ResolveHFToken(); hf != "" {
		buildEnv["HF_TOKEN"] = hf
	}
	return buildCli.Exec(buildCtx, session, comfyui.BuildAssetsScript(), int(protocol.BuildAssetsTimeout.Seconds()), buildEnv, "[build-assets]", func(prefix, line string) {
		p.emitLog("build", prefix, line)
	})
}

func (p *Plugin) runSupervision(ctx context.Context) {
	wdTicker := time.NewTicker(protocol.WatchdogInterval)
	defer wdTicker.Stop()
	syncTicker := time.NewTicker(protocol.OutputSyncInterval)
	defer syncTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-syncTicker.C:
			p.mu.Lock()
			insts := p.sortedInstancesLocked()
			p.mu.Unlock()
			if len(insts) == 0 {
				continue
			}
			if p.prefs.AutoSyncOutputs() {
				for _, inst := range insts {
					inst.mu.Lock()
					ready := inst.state == protocol.StateReady
					inst.mu.Unlock()
					if ready {
						p.syncOneOutputs(ctx, inst)
					}
				}
			}
			p.notifyChanged()
		case <-wdTicker.C:
			p.watchdogTickAll(ctx)
		}
	}
}

func (p *Plugin) watchdogTickAll(ctx context.Context) {
	p.mu.Lock()
	insts := p.sortedInstancesLocked()
	p.mu.Unlock()

	for _, inst := range insts {
		inst.mu.Lock()
		if inst.state != protocol.StateReady {
			inst.mu.Unlock()
			continue
		}
		localURL := inst.localURL
		startedAt := inst.startedAt
		lastAct := inst.lastActivityAt
		activeJobs := inst.activeJobs
		inst.mu.Unlock()

		busy := p.hasActiveModelDownloads(inst)
		if busy {
			inst.mu.Lock()
			inst.lastActivityAt = time.Now()
			lastAct = inst.lastActivityAt
			inst.mu.Unlock()
		}
		if !busy && localURL != "" {
			client := comfyui.NewClient(localURL)
			if b, err := client.QueueBusy(ctx); err == nil && b {
				busy = true
				inst.mu.Lock()
				inst.lastActivityAt = time.Now()
				lastAct = inst.lastActivityAt
				inst.mu.Unlock()
			} else if pid, hErr := client.LatestHistoryPromptID(ctx); hErr == nil && pid != "" {
				inst.mu.Lock()
				if inst.lastComfyPromptID != "" && pid != inst.lastComfyPromptID {
					inst.lastActivityAt = time.Now()
					lastAct = inst.lastActivityAt
				}
				inst.lastComfyPromptID = pid
				inst.mu.Unlock()
			}
		}

		action := watchdog.Evaluate(
			watchdog.Snapshot{
				StartedAt:      startedAt,
				LastActivityAt: lastAct,
				Now:            time.Now(),
				QueueBusy:      busy,
				ActiveJobs:     activeJobs,
			},
			watchdog.Policy{
				IdleTimeout: time.Duration(p.effectiveLocalIdleSeconds()) * time.Second,
				HardMax:     time.Duration(p.opts.HardMaxSeconds) * time.Second,
			},
		)
		if action == watchdog.ActionIdleStop || action == watchdog.ActionHardStop {
			p.emitLog(inst.id, "[watchdog]", fmt.Sprintf("triggering %s", action))
			if err := p.stopOneInstance(ctx, inst, string(action)); err != nil {
				p.emitLog(inst.id, "[watchdog]", fmt.Sprintf("stop error: %v", err))
			}
		}
	}
}

func (p *Plugin) syncOneOutputs(ctx context.Context, inst *runningInstance) int {
	inst.mu.Lock()
	localURL := inst.localURL
	inst.mu.Unlock()
	if localURL == "" {
		return 0
	}

	inst.syncMu.Lock()
	defer inst.syncMu.Unlock()
	client := comfyui.NewClient(localURL)
	entries, err := client.ListHistoryOutputs(ctx)
	if err != nil || len(entries) == 0 {
		return 0
	}
	pulled := 0
	for _, e := range entries {
		key := e.PromptID + ":" + e.File.Subfolder + "/" + e.File.Filename
		if _, seen := inst.syncedKeys[key]; seen {
			continue
		}
		art, dErr := client.DownloadOutput(ctx, key, e.File, p.host.OutputDir)
		if dErr != nil {
			continue
		}
		inst.syncedKeys[key] = struct{}{}
		pulled++
		p.emitLog(inst.id, "[sync]", fmt.Sprintf("auto-saved %s (%d bytes)", art.Filename, art.SizeBytes))
		if p.host.Events != nil {
			p.host.Events.EmitEvent("artifact.synced", map[string]any{
				"plugin_id":   p.id,
				"instance_id": inst.id,
				"filename":    art.Filename,
				"size_bytes":  art.SizeBytes,
				"download_ep": art.DownloadEP,
			})
		}
	}
	if pulled > 0 {
		inst.mu.Lock()
		inst.lastActivityAt = time.Now()
		inst.mu.Unlock()
	}
	return pulled
}

func (p *Plugin) startTunnel(inst *runningInstance, spec colab.TunnelSpec) {
	p.stopTunnel(inst)
	tCtx, cancel := context.WithCancel(context.Background())
	inst.mu.Lock()
	inst.tunnelCancel = cancel
	inst.mu.Unlock()

	colab.StartTunnelSupervisor(tCtx, spec, func(alive bool) {
		inst.mu.Lock()
		inst.tunnelAlive = alive
		inst.mu.Unlock()
	}, func(line string) {
		p.emitLog(inst.id, "[tunnel]", line)
	})
}

func (p *Plugin) stopTunnel(inst *runningInstance) {
	inst.mu.Lock()
	cancel := inst.tunnelCancel
	inst.tunnelCancel = nil
	inst.tunnelAlive = false
	inst.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// HTTPHandler exposes the unified private API under /api/plugins/<id>/* for this plugin's cockpit UI.
func (p *Plugin) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/guide", p.handleGuideIndex)
	mux.HandleFunc("/guide/", p.handleGuideArticle)
	mux.HandleFunc("/overview", p.handleOverview)
	p.registerAccountRoutes(mux)
	p.registerDriveRoutes(mux)
	p.registerCatalogRoutes(mux)
	p.registerInstanceRoutes(mux)
	return mux
}

func (p *Plugin) buildGenerateWorkflow(ctx context.Context, action string, gp comfyui.GenerateParams, profCfg comfyui.ProfileOptions, client *comfyui.Client) (map[string]any, error) {
	if action == "run-workflow" {
		return comfyui.LoadExplicitWorkflow(gp, p.host.WorkflowsDir)
	}
	baseWF, err := comfyui.LoadBaseSDXLWorkflow(p.host.WorkflowsDir)
	if err != nil {
		return nil, err
	}
	fallbackCkpt := profCfg.DefaultCheckpoint
	if strings.TrimSpace(gp.Checkpoint) == "" {
		if ckpts, cErr := client.ListCheckpoints(ctx); cErr == nil && len(ckpts) > 0 {
			fallbackCkpt = ckpts[0]
		}
	}
	return comfyui.BuildSDXLWorkflow(baseWF, gp, fallbackCkpt)
}

func (p *Plugin) handleOverview(w http.ResponseWriter, _ *http.Request) {
	profs := make([]string, 0, len(p.opts.Profiles))
	for k := range p.opts.Profiles {
		profs = append(profs, k)
	}
	sort.Strings(profs)
	recs, sum := p.ledger.List()
	defAccID := ""
	if def, ok := p.accounts.Default(); ok {
		defAccID = def.ID
	}
	outputs := comfyui.ListRecentOutputs(p.host.OutputDir, 0)
	writeJSON(w, http.StatusOK, map[string]any{
		"plugin_id":          p.id,
		"default_hardware":   p.opts.DefaultHardware,
		"default_profile":    p.opts.DefaultProfile,
		"profiles":           profs,
		"hardware_catalog":   colab.HardwareCatalog(),
		"drive_root":         p.effectiveDriveRoot(),
		"drive_config":       p.driveConfigStatus(),
		"accounts":           p.accountViews(),
		"default_account_id": defAccID,
		"usage":              p.overviewUsage(),
		"instances":          p.richInstances(),
		"records":            recs,
		"ledger_summary":     sum,
		"models":             p.models.List(),
		"model_bundles":      p.models.ListBundles(),
		"credentials":        p.creds.Status(),
		"prefs":              p.prefs.Get(),
		"drive_cache":        p.driveCache.Load(),
		"outputs":            outputs,
		"outputs_total":      len(outputs),
	})
}

func (p *Plugin) registerAccountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/accounts", p.handleAccounts)
	mux.HandleFunc("/accounts/oauth/start", p.handleAccountOAuthStart)
	mux.HandleFunc("/accounts/oauth/complete", p.handleAccountOAuthComplete)
	mux.HandleFunc("/accounts/import-system", p.handleAccountImportSystem)
	mux.HandleFunc("/accounts/update", p.handleAccountUpdate)
	mux.HandleFunc("/accounts/refresh", p.handleAccountRefresh)
}

func (p *Plugin) handleAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"accounts":           p.accountViews(),
			"default_account_id": p.defaultAccountID(),
			"usage":              p.overviewUsage(),
		})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "缺少账号 id 参数"})
			return
		}
		if active := p.activeInstancesForAccount(id); active > 0 {
			writeJSON(w, http.StatusConflict, map[string]string{"message": fmt.Sprintf("该账号当前仍有 %d 个运行中的 Colab 实例，请先退卡停机后再移除", active)})
			return
		}
		if err := p.accounts.Delete(id); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted":            id,
			"accounts":           p.accountViews(),
			"default_account_id": p.defaultAccountID(),
			"usage":              p.overviewUsage(),
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET or DELETE"})
	}
}

func (p *Plugin) defaultAccountID() string {
	if def, ok := p.accounts.Default(); ok {
		return def.ID
	}
	return ""
}

func (p *Plugin) handleAccountOAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	oCtx, oCancel := p.detachedContext(protocol.ShortControlTimeout)
	defer oCancel()
	res, err := p.oauth.StartFlow(oCtx, p.opts.ColabBin)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Plugin) handleAccountOAuthComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		FlowID string `json:"flow_id"`
		Code   string `json:"code"`
		Label  string `json:"label"`
		Tier   string `json:"tier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	exCtx, exCancel := p.detachedContext(30 * time.Second)
	creds, email, err := p.oauth.ExchangeCode(exCtx, body.FlowID, body.Code)
	exCancel()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	p.upsertAndRespondAccount(w, creds, colab.AccountMeta{
		Label:  body.Label,
		Email:  email,
		Tier:   body.Tier,
		Source: "oauth_web",
	})
}

func (p *Plugin) handleAccountImportSystem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		Label string `json:"label"`
		Tier  string `json:"tier"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	impCtx, impCancel := p.detachedContext(protocol.ShortControlTimeout)
	creds, err := colab.ReadSystemKeyringCredentials(impCtx, p.opts.ColabBin)
	impCancel()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	email := p.probeImportedAccountEmail(creds)
	p.upsertAndRespondAccount(w, creds, colab.AccountMeta{
		Label:  body.Label,
		Email:  email,
		Tier:   body.Tier,
		Source: "system_import",
	})
}

func (p *Plugin) probeImportedAccountEmail(creds colab.AuthorizedUserCredentials) string {
	tmpDir, err := os.MkdirTemp("", "cp-import-probe-*")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	tmpCred := filepath.Join(tmpDir, "credentials.json")
	tmpSess := filepath.Join(tmpDir, "sessions.json")
	raw, err := json.Marshal(creds)
	if err != nil || os.WriteFile(tmpCred, raw, 0o600) != nil {
		return ""
	}
	wCtx, wCancel := p.detachedContext(12 * time.Second)
	defer wCancel()
	if who, wErr := p.colabCli.WithIsolatedADC(tmpCred, tmpSess).WhoAmI(wCtx); wErr == nil && who.Email != "" {
		return who.Email
	}
	return ""
}

func (p *Plugin) upsertAndRespondAccount(w http.ResponseWriter, creds colab.AuthorizedUserCredentials, meta colab.AccountMeta) {
	saved, updated, err := p.accounts.UpsertAuthorizedUser(creds, meta)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	uCtx, uCancel := p.detachedContext(12 * time.Second)
	_, _ = p.refreshAccountUsage(uCtx, saved.ID)
	uCancel()
	if latest, ok := p.accounts.Get(saved.ID); ok {
		saved = latest
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":  saved,
		"updated":  updated,
		"accounts": p.accountViews(),
		"usage":    p.overviewUsage(),
	})
}

func (p *Plugin) handleAccountUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		ID         string `json:"id"`
		Label      string `json:"label"`
		Tier       string `json:"tier"`
		SetDefault bool   `json:"set_default"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	meta, err := p.accounts.UpdateMeta(body.ID, body.Label, body.Tier, body.SetDefault)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":            meta,
		"accounts":           p.accountViews(),
		"default_account_id": p.defaultAccountID(),
	})
}

func (p *Plugin) handleAccountRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if id := strings.TrimSpace(body.ID); id != "" {
		uCtx, cancel := p.detachedContext(protocol.ShortControlTimeout)
		defer cancel()
		info, err := p.refreshAccountUsage(uCtx, id)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"usage":    info,
			"accounts": p.accountViews(),
			"summary":  p.overviewUsage(),
		})
		return
	}
	uCtx, cancel := p.detachedContext(25 * time.Second)
	defer cancel()
	agg, errs, err := p.refreshAllUsage(uCtx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"usage":    agg,
		"accounts": p.accountViews(),
		"errors":   errs,
	})
}

func (p *Plugin) registerDriveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/credentials", p.handleCredentials)
	mux.HandleFunc("/usage/refresh", p.handleUsageRefresh)
	mux.HandleFunc("/drive/config", p.handleDriveConfig)
	mux.HandleFunc("/drive/import-rclone", p.handleDriveImportRclone)
	mux.HandleFunc("/drive/ssh/ensure", p.handleDriveSSHEnsure)
	mux.HandleFunc("/drive/scan", p.handleDriveScan)
	mux.HandleFunc("/rescue", p.handleRescue)
}

func (p *Plugin) handleCredentials(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, p.creds.Status())
	case http.MethodPost:
		var body struct {
			HFToken string `json:"hf_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		st, err := p.creds.SetHFToken(body.HFToken)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, st)
	case http.MethodDelete:
		st, err := p.creds.ClearHFToken()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, st)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET/POST/DELETE"})
	}
}

func (p *Plugin) handleUsageRefresh(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"account_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if id := strings.TrimSpace(body.AccountID); id != "" {
		uCtx, cancel := p.detachedContext(protocol.ShortControlTimeout)
		defer cancel()
		info, err := p.refreshAccountUsage(uCtx, id)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, info)
		return
	}
	uCtx, cancel := p.detachedContext(25 * time.Second)
	defer cancel()
	info, _, err := p.refreshAllUsage(uCtx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (p *Plugin) handleDriveConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, p.driveConfigStatus())
	case http.MethodPost:
		var body colab.DriveConfigManualUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		if err := p.driveCfg.UpdateManual(body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, p.driveConfigStatus())
	case http.MethodDelete:
		if err := p.driveCfg.Clear(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, p.driveConfigStatus())
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET/POST/DELETE"})
	}
}

func (p *Plugin) handleDriveImportRclone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		RcloneConfig string `json:"rclone_config,omitempty"`
		DriveRemote  string `json:"drive_remote,omitempty"`
		RescueRemote string `json:"rescue_remote,omitempty"`
		DriveRoot    string `json:"drive_root,omitempty"`
		SkipScan     bool   `json:"skip_scan,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	impCtx, impCancel := p.detachedContext(30 * time.Second)
	impRes, err := p.driveCfg.ImportFromRcloneConfig(
		impCtx,
		p.opts.RcloneBin,
		body.RcloneConfig,
		body.DriveRemote,
		body.RescueRemote,
		body.DriveRoot,
	)
	impCancel()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	var snap *colab.DriveScanSnapshot
	scanErrStr := ""
	if !body.SkipScan {
		scanCtx, cancel := p.detachedContext(20 * time.Second)
		s, sErr := p.runDriveScan(scanCtx)
		cancel()
		if sErr != nil {
			scanErrStr = sErr.Error()
		} else {
			snap = &s
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"drive_config": p.driveConfigStatus(),
		"import":       impRes,
		"snapshot":     snap,
		"scan_error":   scanErrStr,
	})
}

func (p *Plugin) handleDriveSSHEnsure(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	_, _, created, err := p.driveCfg.EnsurePortableSSHKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"created":      created,
		"drive_config": p.driveConfigStatus(),
	})
}

func (p *Plugin) handleDriveScan(w http.ResponseWriter, _ *http.Request) {
	scanCtx, cancel := p.detachedContext(45 * time.Second)
	defer cancel()
	snap, err := p.runDriveScan(scanCtx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (p *Plugin) handleRescue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	resCtx, cancel := p.detachedContext(5 * time.Minute)
	defer cancel()
	res, err := p.runEncryptedRescue(resCtx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Plugin) registerCatalogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/prefs", p.handlePrefs)
	mux.HandleFunc("/model-bundles", p.handleModelBundles)
	mux.HandleFunc("/models", p.handleModels)
	mux.HandleFunc("/ledger", p.handleLedger)
}

func (p *Plugin) effectiveLocalIdleSeconds() int {
	if p.prefs != nil {
		if m := p.prefs.IdleTimeoutMinutes(); m > 0 {
			return m * 60
		}
	}
	return p.opts.LocalIdleSeconds
}

func (p *Plugin) effectiveRemoteIdleSeconds() int {
	localSec := p.effectiveLocalIdleSeconds()
	if p.prefs != nil && p.prefs.IdleTimeoutMinutes() > 0 {
		return localSec + 240
	}
	if p.opts.RemoteIdleSeconds > localSec {
		return p.opts.RemoteIdleSeconds
	}
	return localSec + 240
}

func (p *Plugin) handlePrefs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, p.prefs.Get())
	case http.MethodPost:
		var body struct {
			AutoSyncOutputs    *bool `json:"auto_sync_outputs"`
			IdleTimeoutMinutes *int  `json:"idle_timeout_minutes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		if body.AutoSyncOutputs == nil && body.IdleTimeoutMinutes == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "at least one preference field is required"})
			return
		}
		updated, err := p.prefs.Update(body.AutoSyncOutputs, body.IdleTimeoutMinutes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		p.notifyChanged()
		writeJSON(w, http.StatusOK, updated)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET or POST"})
	}
}

func (p *Plugin) handleModelBundles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"bundles": p.models.ListBundles()})
	case http.MethodPost:
		var b comfyui.ModelBundle
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		list, err := p.models.UpsertBundle(b)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"bundles": list})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "missing bundle id"})
			return
		}
		list := p.models.RemoveBundle(id)
		writeJSON(w, http.StatusOK, map[string]any{"bundles": list})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET/POST/DELETE"})
	}
}

func (p *Plugin) handleModels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"models": p.models.List()})
	case http.MethodPost:
		var m comfyui.CatalogModel
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		list, err := p.models.Add(m)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": list})
	case http.MethodDelete:
		list := p.models.Remove(r.URL.Query().Get("filename"))
		writeJSON(w, http.StatusOK, map[string]any{"models": list})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET/POST/DELETE"})
	}
}

func (p *Plugin) handleLedger(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		recs, sum := p.ledger.List()
		writeJSON(w, http.StatusOK, map[string]any{"records": recs, "summary": sum})
	case http.MethodDelete:
		p.ledger.Clear()
		writeJSON(w, http.StatusOK, map[string]any{"cleared": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET or DELETE"})
	}
}

func (p *Plugin) registerInstanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/instances/start", p.handleInstancesStart)
	mux.HandleFunc("/instances/stop", p.handleInstancesStop)
	mux.HandleFunc("/instances/models/pull", p.handleInstancesPullModels)
}

func (p *Plugin) handleInstancesStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		InstanceID      string   `json:"instance_id,omitempty"`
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
	_ = json.NewDecoder(r.Body).Decode(&body)
	rawParams, _ := json.Marshal(StartParams{
		AccountID:       body.AccountID,
		Profile:         body.Profile,
		Version:         body.Version,
		Hardware:        body.Hardware,
		HighMem:         body.HighMem,
		LocalPort:       body.LocalPort,
		SelectedBundles: body.SelectedBundles,
		SelectedModels:  body.SelectedModels,
		SkipAssets:      body.SkipAssets,
	})
	sum, err := p.StartAsync(protocol.StartRequest{
		PluginID:   p.id,
		InstanceID: body.InstanceID,
		Params:     rawParams,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	status := http.StatusAccepted
	if sum.State == protocol.StateReady {
		status = http.StatusOK
	}
	writeJSON(w, status, sum)
}

func (p *Plugin) handleInstancesStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body struct {
		InstanceID string `json:"instance_id,omitempty"`
		Reason     string `json:"reason,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if err := p.Stop(context.Background(), body.InstanceID, body.Reason); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": p.richInstances()})
}

func ptrIfPos(v float64) *float64 {
	if v <= 0 {
		return nil
	}
	cp := v
	return &cp
}

func sanitizeSessionName(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "comfy"
	}
	return b.String()
}

func formatDurationShort(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	m := sec / 60
	s := sec % 60
	if m >= 60 {
		return fmt.Sprintf("%dh %dm", m/60, m%60)
	}
	return fmt.Sprintf("%dm %ds", m, s)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func validateWorkflowFilename(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("workflow filename cannot be empty")
	}
	if strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..") || name == "." {
		return "", fmt.Errorf("unsafe workflow filename %q (must be a plain .json basename)", raw)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("unsafe workflow filename %q (contains control characters)", raw)
		}
	}
	if !strings.HasSuffix(strings.ToLower(name), ".json") {
		return "", fmt.Errorf("workflow filename %q must end with .json", raw)
	}
	return name, nil
}

func collectBuildWorkflows(inline map[string]string, filePaths []string) (map[string]string, error) {
	if len(inline) == 0 && len(filePaths) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(inline)+len(filePaths))
	for _, fp := range filePaths {
		cleanPath := strings.TrimSpace(fp)
		if cleanPath == "" {
			continue
		}
		name, err := validateWorkflowFilename(filepath.Base(cleanPath))
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(cleanPath)
		if err != nil {
			return nil, fmt.Errorf("read workflow file %q: %w", cleanPath, err)
		}
		trimmed := bytesTrimBOM(raw)
		if !json.Valid(trimmed) {
			return nil, fmt.Errorf("workflow file %q does not contain valid JSON", cleanPath)
		}
		out[name] = string(trimmed)
	}
	inlineKeys := make([]string, 0, len(inline))
	for k := range inline {
		inlineKeys = append(inlineKeys, k)
	}
	sort.Strings(inlineKeys)
	for _, rawName := range inlineKeys {
		name, err := validateWorkflowFilename(rawName)
		if err != nil {
			return nil, err
		}
		content := strings.TrimSpace(inline[rawName])
		if !json.Valid([]byte(content)) {
			return nil, fmt.Errorf("inline workflow %q does not contain valid JSON", name)
		}
		out[name] = content
	}
	return out, nil
}

func bytesTrimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

var (
	_ plugin.ScenarioPlugin    = (*Plugin)(nil)
	_ plugin.UIProvider        = (*Plugin)(nil)
	_ plugin.HTTPRouteProvider = (*Plugin)(nil)
)
