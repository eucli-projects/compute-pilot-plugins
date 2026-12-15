package comfyuicolab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"compute-pilot-plugins/internal/plugin"
	"compute-pilot-plugins/modules/colab"
	"compute-pilot-plugins/modules/comfyui"
)

func TestOptionsRejectsInvalidStaggeredWatchdog(t *testing.T) {
	if _, err := ParseOptions(map[string]any{
		"local_idle_seconds":  600,
		"remote_idle_seconds": 600,
	}); err == nil {
		t.Fatalf("expected error when remote_idle_seconds <= local_idle_seconds")
	}
}

func TestDefaultLocalPortAvoidsCommonLocalComfyUIPorts(t *testing.T) {
	opts, err := ParseOptions(nil)
	if err != nil {
		t.Fatalf("ParseOptions(nil) failed: %v", err)
	}
	if opts.DefaultLocalPort != 18188 {
		t.Fatalf("expected default_local_port=18188 (away from local 8188/9188), got %d", opts.DefaultLocalPort)
	}
	if opts.RemotePort != 8188 {
		t.Fatalf("expected remote_port=8188 inside Colab VM, got %d", opts.RemotePort)
	}
	cli := colab.NewClient(colab.ClientConfig{
		ColabBin:    "colab",
		SSHBin:      "ssh",
		SSHHost:     "colab-default-8188",
		SessionName: opts.SessionName,
	})
	spec := cli.BuildTunnelSpec("comfy", "http://127.0.0.1:18188", opts.RemotePort)
	joined := ""
	for _, a := range spec.Args {
		joined += " " + a
	}
	if !bytes.Contains([]byte(joined), []byte("127.0.0.1:18188:127.0.0.1:8188")) {
		t.Fatalf("expected SSH tunnel forward 127.0.0.1:18188 -> remote 127.0.0.1:8188, got:%s", joined)
	}
}

func TestScenarioAssemblyOverviewIncludesFullHardwareCatalogAndModelCRUD(t *testing.T) {
	tmp := t.TempDir()
	p, err := Factory("comfyui-colab", map[string]any{
		"default_hardware": "L4",
		"default_profile":  "image",
	})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	hp := p.(plugin.HTTPRouteProvider).HTTPHandler()

	// Add model via POST /models
	body := bytes.NewBufferString(`{"filename":"test.safetensors","subdir":"checkpoints","url":"https://example.com/test.safetensors"}`)
	req := httptest.NewRequest(http.MethodPost, "/models", body)
	rec := httptest.NewRecorder()
	hp.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /models failed: %d %s", rec.Code, rec.Body.String())
	}

	// Read unified /overview and verify all 8 Colab accelerators are exposed with specs
	req2 := httptest.NewRequest(http.MethodGet, "/overview", nil)
	rec2 := httptest.NewRecorder()
	hp.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /overview failed: %d", rec2.Code)
	}
	var ov struct {
		PluginID        string                 `json:"plugin_id"`
		Models          []comfyui.CatalogModel `json:"models"`
		HardwareCatalog []colab.HardwareSpec   `json:"hardware_catalog"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview failed: %v", err)
	}
	if ov.PluginID != "comfyui-colab" || len(ov.Models) != 1 {
		t.Fatalf("unexpected overview payload: %+v", ov)
	}
	if len(ov.HardwareCatalog) != 8 {
		t.Fatalf("expected 8 verified Colab accelerators in hardware_catalog, got %d", len(ov.HardwareCatalog))
	}

	// Save HuggingFace token in plugin data via POST /credentials and verify masked overview (never plaintext!)
	rawSecret := "hf_pluginOwnedSecretXYZ1234"
	reqTok := httptest.NewRequest(http.MethodPost, "/credentials", bytes.NewBufferString(`{"hf_token":"`+rawSecret+`"}`))
	recTok := httptest.NewRecorder()
	hp.ServeHTTP(recTok, reqTok)
	if recTok.Code != http.StatusOK {
		t.Fatalf("POST /credentials failed: %d %s", recTok.Code, recTok.Body.String())
	}
	if bytes.Contains(recTok.Body.Bytes(), []byte(rawSecret)) {
		t.Fatalf("POST /credentials leaked raw secret in response: %s", recTok.Body.String())
	}

	reqOv3 := httptest.NewRequest(http.MethodGet, "/overview", nil)
	recOv3 := httptest.NewRecorder()
	hp.ServeHTTP(recOv3, reqOv3)
	if bytes.Contains(recOv3.Body.Bytes(), []byte(rawSecret)) {
		t.Fatalf("GET /overview leaked raw secret: %s", recOv3.Body.String())
	}
	var ovCred struct {
		Credentials comfyui.CredentialsStatus `json:"credentials"`
	}
	if err := json.Unmarshal(recOv3.Body.Bytes(), &ovCred); err != nil {
		t.Fatalf("decode credentials overview: %v", err)
	}
	if !ovCred.Credentials.HFTokenConfigured || ovCred.Credentials.HFTokenSource != "plugin_data" || ovCred.Credentials.HFTokenMasked != "hf_plug••••1234" {
		t.Fatalf("unexpected credentials overview: %+v", ovCred.Credentials)
	}

	// Delete token via DELETE /credentials
	reqDel := httptest.NewRequest(http.MethodDelete, "/credentials", nil)
	recDel := httptest.NewRecorder()
	hp.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE /credentials failed: %d %s", recDel.Code, recDel.Body.String())
	}
}

func TestMultiAccountPoolEndpointsZeroSecretLeakAndActiveGuard(t *testing.T) {
	tmp := t.TempDir()
	rawPlugin, err := Factory("comfyui-colab", map[string]any{
		"default_hardware": "L4",
		"default_profile":  "image",
	})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	p := rawPlugin.(*Plugin)
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	secretPro := "1//secret-refresh-pro"
	secretUltra := "1//secret-refresh-ultra"
	accPro, _, err := p.accounts.UpsertAuthorizedUser(colab.AuthorizedUserCredentials{
		ClientID:     "cid-test",
		ClientSecret: "csec-test",
		RefreshToken: secretPro,
	}, colab.AccountMeta{
		Label:  "Pro 主号",
		Email:  "pro@example.com",
		Tier:   "Pro",
		Source: "system_import",
	})
	if err != nil {
		t.Fatalf("upsert pro: %v", err)
	}
	accUltra, _, err := p.accounts.UpsertAuthorizedUser(colab.AuthorizedUserCredentials{
		ClientID:     "cid-test",
		ClientSecret: "csec-test",
		RefreshToken: secretUltra,
	}, colab.AccountMeta{
		Label:  "Ultra 2000",
		Email:  "ultra@example.com",
		Tier:   "Ultra",
		Source: "oauth_web",
	})
	if err != nil {
		t.Fatalf("upsert ultra: %v", err)
	}
	_ = p.accounts.SaveUsage(accPro.ID, colab.UsageInfo{Balance: 198.5, HasBalance: true, HourlyRate: 0, HasRate: true}, "")
	_ = p.accounts.SaveUsage(accUltra.ID, colab.UsageInfo{Balance: 2000, HasBalance: true, HourlyRate: 2.5, HasRate: true}, "")

	hp := p.HTTPHandler()

	// Overview must expose both accounts + aggregated 2198.5 CU and ZERO secrets
	recOv := httptest.NewRecorder()
	hp.ServeHTTP(recOv, httptest.NewRequest(http.MethodGet, "/overview", nil))
	if recOv.Code != http.StatusOK {
		t.Fatalf("GET /overview failed: %d", recOv.Code)
	}
	bodyStr := recOv.Body.String()
	for _, secret := range []string{secretPro, secretUltra, "csec-test"} {
		if bytes.Contains(recOv.Body.Bytes(), []byte(secret)) {
			t.Fatalf("GET /overview leaked secret %q: %s", secret, bodyStr)
		}
	}
	var ov struct {
		Accounts         []accountView    `json:"accounts"`
		DefaultAccountID string           `json:"default_account_id"`
		Usage            *colab.UsageInfo `json:"usage"`
	}
	if err := json.Unmarshal(recOv.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ov.Accounts) != 2 || ov.DefaultAccountID != accPro.ID || ov.Usage == nil || ov.Usage.Balance != 2198.5 || ov.Usage.HourlyRate != 2.5 {
		t.Fatalf("unexpected overview multi-account state: %+v usage=%+v", ov, ov.Usage)
	}

	// Switch default to Ultra via POST /accounts/update
	updReq := httptest.NewRequest(http.MethodPost, "/accounts/update", bytes.NewBufferString(`{"id":"`+accUltra.ID+`","label":"Ultra 20x","tier":"Ultra","set_default":true}`))
	recUpd := httptest.NewRecorder()
	hp.ServeHTTP(recUpd, updReq)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("POST /accounts/update failed: %d %s", recUpd.Code, recUpd.Body.String())
	}

	// Simulate an active running instance on Ultra -> DELETE must reject with 409 Conflict
	p.mu.Lock()
	p.instances["inst-ultra"] = &runningInstance{id: "inst-ultra", accountID: accUltra.ID, state: "ready"}
	p.mu.Unlock()
	recDelBusy := httptest.NewRecorder()
	hp.ServeHTTP(recDelBusy, httptest.NewRequest(http.MethodDelete, "/accounts?id="+accUltra.ID, nil))
	if recDelBusy.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting busy account, got %d %s", recDelBusy.Code, recDelBusy.Body.String())
	}

	// Remove simulated instance, then DELETE succeeds
	p.mu.Lock()
	delete(p.instances, "inst-ultra")
	p.mu.Unlock()
	recDelOK := httptest.NewRecorder()
	hp.ServeHTTP(recDelOK, httptest.NewRequest(http.MethodDelete, "/accounts?id="+accUltra.ID, nil))
	if recDelOK.Code != http.StatusOK {
		t.Fatalf("DELETE /accounts failed: %d %s", recDelOK.Code, recDelOK.Body.String())
	}
	if p.accounts.Count() != 1 {
		t.Fatalf("expected 1 account remaining, got %d", p.accounts.Count())
	}
}

func TestAutoSyncOutputsTogglePersistenceAndStrictGating(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "plugin")
	outDir := filepath.Join(tmp, "outputs")
	_ = os.MkdirAll(outDir, 0o755)

	var historyHits atomic.Int32
	mockComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/history":
			historyHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"p1":{"outputs":{"9":{"images":[{"filename":"sample.png","subfolder":"","type":"output"}]}}}}`))
		case "/view":
			_, _ = w.Write([]byte("FAKEPNGDATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockComfy.Close()

	newPlugin := func() *Plugin {
		raw, err := Factory("comfyui-colab", map[string]any{
			"default_hardware": "L4",
			"default_profile":  "image",
			"colab_bin":        "nonexistent-colab-for-unit-test",
		})
		if err != nil {
			t.Fatalf("Factory failed: %v", err)
		}
		pl := raw.(*Plugin)
		if err := pl.Init(context.Background(), plugin.HostContext{
			PluginID:      "comfyui-colab",
			DataDir:       dataDir,
			GlobalDataDir: tmp,
			OutputDir:     outDir,
		}); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		return pl
	}

	p1 := newPlugin()
	hp1 := p1.HTTPHandler()

	// Default must be true
	recGet := httptest.NewRecorder()
	hp1.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/prefs", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /prefs failed: %d", recGet.Code)
	}
	var pr PluginPrefs
	if err := json.Unmarshal(recGet.Body.Bytes(), &pr); err != nil || !pr.AutoSyncOutputs {
		t.Fatalf("expected default auto_sync_outputs=true, got %+v err=%v", pr, err)
	}

	// Toggle OFF via POST /prefs
	recPost := httptest.NewRecorder()
	hp1.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/prefs", bytes.NewBufferString(`{"auto_sync_outputs":false}`)))
	if recPost.Code != http.StatusOK {
		t.Fatalf("POST /prefs failed: %d %s", recPost.Code, recPost.Body.String())
	}
	_ = p1.Shutdown(context.Background())

	// Reload fresh Plugin instance on same DataDir -> must persist false!
	p2 := newPlugin()
	defer func() { _ = p2.Shutdown(context.Background()) }()
	if p2.prefs.AutoSyncOutputs() {
		t.Fatalf("expected auto_sync_outputs=false to persist across restart")
	}

	// When disabled, stopOneInstance must NOT call /history or download any files
	instDisabled := &runningInstance{
		id:         "inst-off",
		state:      "ready",
		localURL:   mockComfy.URL,
		syncedKeys: make(map[string]struct{}),
	}
	p2.mu.Lock()
	p2.instances[instDisabled.id] = instDisabled
	p2.mu.Unlock()
	_ = p2.stopOneInstance(context.Background(), instDisabled, "test_off")
	if hits := historyHits.Load(); hits != 0 {
		t.Fatalf("expected 0 /history requests while auto_sync_outputs=false, got %d", hits)
	}
	if entries, _ := os.ReadDir(outDir); len(entries) != 0 {
		t.Fatalf("expected 0 downloaded files while auto_sync_outputs=false, got %d", len(entries))
	}

	// Toggle ON via POST /prefs -> stopOneInstance MUST sweep & download output
	hp2 := p2.HTTPHandler()
	recOn := httptest.NewRecorder()
	hp2.ServeHTTP(recOn, httptest.NewRequest(http.MethodPost, "/prefs", bytes.NewBufferString(`{"auto_sync_outputs":true}`)))
	if recOn.Code != http.StatusOK {
		t.Fatalf("POST /prefs true failed: %d", recOn.Code)
	}
	instEnabled := &runningInstance{
		id:         "inst-on",
		state:      "ready",
		localURL:   mockComfy.URL,
		syncedKeys: make(map[string]struct{}),
	}
	p2.mu.Lock()
	p2.instances[instEnabled.id] = instEnabled
	p2.mu.Unlock()
	_ = p2.stopOneInstance(context.Background(), instEnabled, "test_on")
	if hits := historyHits.Load(); hits == 0 {
		t.Fatalf("expected /history sweep when auto_sync_outputs=true, got 0 hits")
	}
	if entries, _ := os.ReadDir(outDir); len(entries) != 1 {
		t.Fatalf("expected 1 downloaded file when auto_sync_outputs=true, got %d", len(entries))
	}
}

func TestFreeSubdirAndModelBundlesHTTPRoutes(t *testing.T) {
	tmp := t.TempDir()
	raw, err := Factory("comfyui-colab", map[string]any{"default_hardware": "L4", "default_profile": "image"})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	p := raw.(*Plugin)
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()
	hp := p.HTTPHandler()

	// Reject traversal subdir
	recBad := httptest.NewRecorder()
	hp.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/models", bytes.NewBufferString(`{"filename":"x.safetensors","subdir":"../escape","url":"https://example.com/x"}`)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsafe subdir, got %d %s", recBad.Code, recBad.Body.String())
	}

	// Accept modern free-form subdirs
	for _, payload := range []string{
		`{"filename":"model_main.safetensors","subdir":"diffusion_models","url":"https://example.com/main"}`,
		`{"filename":"model_te.safetensors","subdir":"text_encoders","url":"https://example.com/te"}`,
	} {
		rec := httptest.NewRecorder()
		hp.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/models", bytes.NewBufferString(payload)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /models failed for %s: %d %s", payload, rec.Code, rec.Body.String())
		}
	}

	// Create bundle via POST /model-bundles
	recB := httptest.NewRecorder()
	hp.ServeHTTP(recB, httptest.NewRequest(http.MethodPost, "/model-bundles", bytes.NewBufferString(`{"name":"Suite A","description":"Two-file kit","models":["model_main.safetensors","model_te.safetensors"]}`)))
	if recB.Code != http.StatusOK {
		t.Fatalf("POST /model-bundles failed: %d %s", recB.Code, recB.Body.String())
	}
	var bResp struct {
		Bundles []comfyui.ModelBundle `json:"bundles"`
	}
	if err := json.Unmarshal(recB.Body.Bytes(), &bResp); err != nil || len(bResp.Bundles) != 1 {
		t.Fatalf("unexpected bundle response: %+v err=%v", bResp, err)
	}

	// Verify /overview includes prefs & model_bundles
	recOv := httptest.NewRecorder()
	hp.ServeHTTP(recOv, httptest.NewRequest(http.MethodGet, "/overview", nil))
	var ov struct {
		Prefs        PluginPrefs           `json:"prefs"`
		ModelBundles []comfyui.ModelBundle `json:"model_bundles"`
	}
	if err := json.Unmarshal(recOv.Body.Bytes(), &ov); err != nil || !ov.Prefs.AutoSyncOutputs || len(ov.ModelBundles) != 1 {
		t.Fatalf("unexpected overview prefs/bundles: %+v err=%v", ov, err)
	}

	// Delete bundle via DELETE /model-bundles
	recDel := httptest.NewRecorder()
	hp.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/model-bundles?id="+bResp.Bundles[0].ID, nil))
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE /model-bundles failed: %d %s", recDel.Code, recDel.Body.String())
	}
	if len(p.models.ListBundles()) != 0 {
		t.Fatalf("expected 0 bundles after delete")
	}
}

func TestPortableDriveConfigImportManualPersistenceAndZeroSecretLeak(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "plugin")
	outDir := filepath.Join(tmp, "outputs")
	confPath := filepath.Join(tmp, "local_rclone.conf")

	testClientVal := "dummy-client-val"
	testRefreshVal := "dummy-refresh-val"
	testPassVal := "dummy-pass-val"
	rcloneContent := `[personal_drive]
type = drive
client_id = cid-sample-1234567890
client_secret = ` + testClientVal + `
token = {"access_token":"at","refresh_token":"` + testRefreshVal + `"}

[personal_rescue]
type = crypt
remote = personal_drive:ComfyUI_Colab/rescue_enc
password = ` + testPassVal + `
password2 = salt-demo
`
	if err := os.WriteFile(confPath, []byte(rcloneContent), 0o600); err != nil {
		t.Fatal(err)
	}

	makePlugin := func() *Plugin {
		raw, err := Factory("comfyui-colab", map[string]any{
			"default_hardware": "L4",
			"default_profile":  "image",
			"rclone_bin":       "nonexistent-rclone-bin",
		})
		if err != nil {
			t.Fatalf("Factory failed: %v", err)
		}
		pl := raw.(*Plugin)
		if err := pl.Init(context.Background(), plugin.HostContext{
			PluginID:      "comfyui-colab",
			DataDir:       dataDir,
			GlobalDataDir: tmp,
			OutputDir:     outDir,
		}); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		return pl
	}

	p1 := makePlugin()
	hp1 := p1.HTTPHandler()

	// Clean-room initial state must have drive/rescue/ssh unconfigured
	recInit := httptest.NewRecorder()
	hp1.ServeHTTP(recInit, httptest.NewRequest(http.MethodGet, "/drive/config", nil))
	if recInit.Code != http.StatusOK {
		t.Fatalf("GET /drive/config failed: %d", recInit.Code)
	}
	var stInit colab.DriveConfigStatus
	if err := json.Unmarshal(recInit.Body.Bytes(), &stInit); err != nil || stInit.DriveConfigured || stInit.RescueConfigured || stInit.DriveRoot != "ComfyUI_Colab" {
		t.Fatalf("unexpected clean-room drive config: %+v err=%v", stInit, err)
	}

	// 1-click import from rclone.conf (skip_scan=true in unit test to avoid external network)
	impPayload, _ := json.Marshal(map[string]any{
		"rclone_config": confPath,
		"drive_root":    "ComfyUI_Colab",
		"skip_scan":     true,
	})
	recImp := httptest.NewRecorder()
	hp1.ServeHTTP(recImp, httptest.NewRequest(http.MethodPost, "/drive/import-rclone", bytes.NewReader(impPayload)))
	if recImp.Code != http.StatusOK {
		t.Fatalf("POST /drive/import-rclone failed: %d %s", recImp.Code, recImp.Body.String())
	}
	for _, secret := range []string{testClientVal, testRefreshVal, testPassVal} {
		if bytes.Contains(recImp.Body.Bytes(), []byte(secret)) {
			t.Fatalf("POST /drive/import-rclone leaked secret %q: %s", secret, recImp.Body.String())
		}
	}
	_ = p1.Shutdown(context.Background())

	// Reload plugin on same DataDir -> portable Drive, Rescue, and SSH keypair must persist!
	p2 := makePlugin()
	defer func() { _ = p2.Shutdown(context.Background()) }()
	hp2 := p2.HTTPHandler()

	recOv := httptest.NewRecorder()
	hp2.ServeHTTP(recOv, httptest.NewRequest(http.MethodGet, "/overview", nil))
	if recOv.Code != http.StatusOK {
		t.Fatalf("GET /overview failed: %d", recOv.Code)
	}
	for _, secret := range []string{testClientVal, testRefreshVal, testPassVal} {
		if bytes.Contains(recOv.Body.Bytes(), []byte(secret)) {
			t.Fatalf("GET /overview leaked secret %q", secret)
		}
	}
	var ov struct {
		DriveRoot   string                  `json:"drive_root"`
		DriveConfig colab.DriveConfigStatus `json:"drive_config"`
	}
	if err := json.Unmarshal(recOv.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if !ov.DriveConfig.DriveConfigured || ov.DriveConfig.DriveSource != "plugin_data" ||
		!ov.DriveConfig.RescueConfigured || ov.DriveConfig.RescueSource != "plugin_data" ||
		!ov.DriveConfig.SSHKeyConfigured || ov.DriveConfig.SSHKeySource != "plugin_data" {
		t.Fatalf("unexpected persisted DriveConfigStatus in /overview: %+v", ov.DriveConfig)
	}

	// Manual update of drive_root via POST /drive/config
	recUpd := httptest.NewRecorder()
	hp2.ServeHTTP(recUpd, httptest.NewRequest(http.MethodPost, "/drive/config", bytes.NewBufferString(`{"drive_root":"Custom_Comfy_Root"}`)))
	if recUpd.Code != http.StatusOK {
		t.Fatalf("POST /drive/config failed: %d %s", recUpd.Code, recUpd.Body.String())
	}
	if p2.effectiveDriveRoot() != "Custom_Comfy_Root" {
		t.Fatalf("expected updated drive_root=Custom_Comfy_Root, got %q", p2.effectiveDriveRoot())
	}

	// Idempotent POST /drive/ssh/ensure
	recSSH := httptest.NewRecorder()
	hp2.ServeHTTP(recSSH, httptest.NewRequest(http.MethodPost, "/drive/ssh/ensure", nil))
	if recSSH.Code != http.StatusOK {
		t.Fatalf("POST /drive/ssh/ensure failed: %d %s", recSSH.Code, recSSH.Body.String())
	}

	// DELETE /drive/config clears portable Drive & Rescue config cleanly
	recClr := httptest.NewRecorder()
	hp2.ServeHTTP(recClr, httptest.NewRequest(http.MethodDelete, "/drive/config", nil))
	if recClr.Code != http.StatusOK {
		t.Fatalf("DELETE /drive/config failed: %d %s", recClr.Code, recClr.Body.String())
	}
	var stCleared colab.DriveConfigStatus
	if err := json.Unmarshal(recClr.Body.Bytes(), &stCleared); err != nil || stCleared.DriveConfigured || stCleared.RescueConfigured || !stCleared.SSHKeyConfigured {
		t.Fatalf("unexpected DriveConfigStatus after DELETE: %+v err=%v", stCleared, err)
	}
}

func TestPluginDynamicGuideRoutesAndStrangerCleanliness(t *testing.T) {
	tmp := t.TempDir()
	raw, err := Factory("comfyui-colab", map[string]any{"default_hardware": "L4", "default_profile": "image"})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	p := raw.(*Plugin)
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()
	hp := p.HTTPHandler()

	recIdx := httptest.NewRecorder()
	hp.ServeHTTP(recIdx, httptest.NewRequest(http.MethodGet, "/guide", nil))
	if recIdx.Code != http.StatusOK {
		t.Fatalf("GET /guide failed: %d %s", recIdx.Code, recIdx.Body.String())
	}
	var idx struct {
		Version string `json:"version"`
		Topics  []struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			Summary    string `json:"summary"`
			WhenToRead string `json:"when_to_read"`
		} `json:"topics"`
	}
	if err := json.Unmarshal(recIdx.Body.Bytes(), &idx); err != nil {
		t.Fatalf("decode /guide failed: %v", err)
	}
	if idx.Version == "" || len(idx.Topics) != 5 {
		t.Fatalf("expected 5 guide topics with version, got %+v", idx)
	}

	for _, tp := range idx.Topics {
		recArt := httptest.NewRecorder()
		hp.ServeHTTP(recArt, httptest.NewRequest(http.MethodGet, "/guide/"+tp.ID, nil))
		if recArt.Code != http.StatusOK {
			t.Fatalf("GET /guide/%s failed: %d %s", tp.ID, recArt.Code, recArt.Body.String())
		}
		var art struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(recArt.Body.Bytes(), &art); err != nil || art.ID != tp.ID || len(art.Content) < 100 {
			t.Fatalf("unexpected article for %s: %+v err=%v", tp.ID, art, err)
		}
		// Stranger's-Eye cleanliness: no local Windows drive paths or real personal emails
		for _, forbidden := range []string{"C:\\Users\\", "E:\\", "@gmail.com"} {
			if bytes.Contains(recArt.Body.Bytes(), []byte(forbidden)) {
				t.Fatalf("guide topic %s leaked personal token %q", tp.ID, forbidden)
			}
		}
	}

	rec404 := httptest.NewRecorder()
	hp.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/guide/nonexistent-topic", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown guide topic, got %d", rec404.Code)
	}
}

func TestCollectBuildWorkflowsValidationAndMerging(t *testing.T) {
	tmp := t.TempDir()
	wf1Path := filepath.Join(tmp, "01-canvas.json")
	if err := os.WriteFile(wf1Path, []byte("\xef\xbb\xbf{\"nodes\": [], \"links\": []}"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := collectBuildWorkflows(
		map[string]string{"02-inline.json": `{"nodes":[{"id":1}]}`},
		[]string{wf1Path},
	)
	if err != nil {
		t.Fatalf("collectBuildWorkflows valid input failed: %v", err)
	}
	if len(got) != 2 || got["01-canvas.json"] == "" || got["02-inline.json"] == "" {
		t.Fatalf("unexpected merged workflows: %+v", got)
	}

	// Reject path traversal filename
	if _, err := collectBuildWorkflows(map[string]string{"../escape.json": `{}`}, nil); err == nil {
		t.Fatalf("expected error for path traversal workflow name")
	}
	// Reject non-.json extension
	if _, err := collectBuildWorkflows(map[string]string{"bad.txt": `{}`}, nil); err == nil {
		t.Fatalf("expected error for non-.json workflow name")
	}
	// Reject malformed JSON
	if _, err := collectBuildWorkflows(map[string]string{"broken.json": `{not json`}, nil); err == nil {
		t.Fatalf("expected error for invalid JSON workflow content")
	}
	// Reject missing file path
	if _, err := collectBuildWorkflows(nil, []string{filepath.Join(tmp, "missing.json")}); err == nil {
		t.Fatalf("expected error for missing workflow file")
	}
}

func TestStartAndStopEndpointsDecoupledFromHTTPRequestCancellation(t *testing.T) {
	tmp := t.TempDir()
	raw, err := Factory("comfyui-colab", map[string]any{
		"default_hardware": "L4",
		"default_profile":  "image",
		"colab_bin":        "nonexistent-colab-for-unit-test",
	})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	p := raw.(*Plugin)
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	bootStarted := make(chan struct{})
	releaseBoot := make(chan struct{})
	var bootCtxCancelled atomic.Bool

	p.bootOverride = func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error) {
		close(bootStarted)
		select {
		case <-ctx.Done():
			bootCtxCancelled.Store(true)
			return inst.sessionName, nil, 0, ctx.Err()
		case <-releaseBoot:
			if ctx.Err() != nil {
				bootCtxCancelled.Store(true)
				return inst.sessionName, nil, 0, ctx.Err()
			}
			return inst.sessionName, nil, 2.73, nil
		}
	}

	hp := p.HTTPHandler()

	// 1. POST /instances/start must return 202 Accepted immediately with state="starting"
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/instances/start", bytes.NewBufferString(`{"hardware":"L4","profile":"image"}`)).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	hp.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted from /instances/start, got %d %s", rec.Code, rec.Body.String())
	}
	var startSum struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startSum); err != nil || startSum.ID != "primary" || startSum.State != "starting" {
		t.Fatalf("unexpected async start response: %+v err=%v", startSum, err)
	}

	select {
	case <-bootStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("boot goroutine did not start promptly")
	}

	// 2. Simulate frontend page switch / iframe reload: abort HTTP request context immediately!
	cancelReq()
	time.Sleep(50 * time.Millisecond)

	if bootCtxCancelled.Load() {
		t.Fatalf("boot context MUST NOT be cancelled when frontend HTTP request aborts")
	}
	insts := p.Instances()
	if len(insts) != 1 || insts[0].State != "starting" {
		t.Fatalf("expected primary still starting after HTTP cancel, got %+v", insts)
	}

	// 3. Finish boot -> instance transitions cleanly to ready!
	close(releaseBoot)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur := p.Instances()
		if len(cur) == 1 && cur[0].State == "ready" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cur := p.Instances()
	if len(cur) != 1 || cur[0].State != "ready" {
		t.Fatalf("expected primary to become ready after HTTP cancel, got %+v", cur)
	}

	// 4. Explicit Stop while a new instance is still starting MUST cancel its boot cleanly even if Stop's HTTP ctx is cancelled
	boot2Started := make(chan struct{})
	boot2Done := make(chan error, 1)
	p.bootOverride = func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error) {
		close(boot2Started)
		<-ctx.Done()
		boot2Done <- ctx.Err()
		return inst.sessionName, nil, 0, ctx.Err()
	}

	rec2 := httptest.NewRecorder()
	hp.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/instances/start", bytes.NewBufferString(`{"instance_id":"inst-cancel","hardware":"L4","profile":"image"}`)))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for inst-cancel, got %d %s", rec2.Code, rec2.Body.String())
	}
	<-boot2Started

	stopCtx, cancelStop := context.WithCancel(context.Background())
	cancelStop() // Already-cancelled HTTP ctx must NOT stop explicit release!
	recStop := httptest.NewRecorder()
	hp.ServeHTTP(recStop, httptest.NewRequest(http.MethodPost, "/instances/stop", bytes.NewBufferString(`{"instance_id":"inst-cancel","reason":"user_abort"}`)).WithContext(stopCtx))
	if recStop.Code != http.StatusOK {
		t.Fatalf("expected 200 from /instances/stop, got %d %s", recStop.Code, recStop.Body.String())
	}
	select {
	case err := <-boot2Done:
		if err == nil {
			t.Fatalf("expected boot2 context cancelled on explicit stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("explicit stop did not cancel in-flight starting instance")
	}
}
