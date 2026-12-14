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
