package comfyuicolab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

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
