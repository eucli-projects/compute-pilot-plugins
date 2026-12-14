package comfyui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestComfyClientHTTPWorkflowAndDownload(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/system_stats":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"system":{"os":"linux"}}`))
		case "/queue":
			_, _ = w.Write([]byte(`{"queue_running":[["job-1"]],"queue_pending":[]}`))
		case "/object_info/CheckpointLoaderSimple":
			_, _ = w.Write([]byte(`{"CheckpointLoaderSimple":{"input":{"required":{"ckpt_name":[["sdxl_a.safetensors","sdxl_b.safetensors"]]}}}}`))
		case "/prompt":
			_, _ = w.Write([]byte(`{"prompt_id":"p-123"}`))
		case "/history/p-123":
			_, _ = w.Write([]byte(`{"p-123":{"status":{"status_str":"success","completed":true},"outputs":{"9":{"images":[{"filename":"out.png","subfolder":"","type":"output"}]}}}}`))
		case "/view":
			_, _ = w.Write([]byte("PNG_DATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	cli := NewClient(ts.URL)
	ctx := context.Background()

	if !cli.Healthy(ctx) {
		t.Fatalf("expected healthy")
	}
	busy, err := cli.QueueBusy(ctx)
	if err != nil || !busy {
		t.Fatalf("expected busy=true, got busy=%v err=%v", busy, err)
	}
	ckpts, err := cli.ListCheckpoints(ctx)
	if err != nil || len(ckpts) != 2 || ckpts[0] != "sdxl_a.safetensors" {
		t.Fatalf("unexpected checkpoints: %v err=%v", ckpts, err)
	}
	pid, err := cli.SubmitPrompt(ctx, map[string]any{"1": map[string]any{}})
	if err != nil || pid != "p-123" {
		t.Fatalf("unexpected prompt_id: %q err=%v", pid, err)
	}
	files, err := cli.WaitForOutputs(ctx, pid)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected outputs: %+v err=%v", files, err)
	}
	dest := t.TempDir()
	art, err := cli.DownloadOutput(ctx, "k1", files[0], dest)
	if err != nil || art.SizeBytes != 8 {
		t.Fatalf("download failed: %+v err=%v", art, err)
	}
}

func TestUniqueFilenameUIWorkflowsAndModelStore(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 2, 3, 4, 0, time.UTC)
	n1 := UniqueOutputFilename(dir, "img_00001_.png", now)
	_ = os.WriteFile(filepath.Join(dir, n1), []byte("x"), 0o644)
	n2 := UniqueOutputFilename(dir, "img_00001_.png", now)
	if n1 == n2 {
		t.Fatalf("expected unique filename, got duplicate %q", n1)
	}

	wfDir := t.TempDir()
	uiWF := `{"nodes":[{"id":1,"type":"CheckpointLoaderSimple","widgets_values":[""]}],"links":[]}`
	_ = os.WriteFile(filepath.Join(wfDir, "demo.json"), []byte(uiWF), 0o644)
	loaded := LoadUIWorkflowsFromDir(wfDir, "demo.safetensors")
	if len(loaded) != 1 || !bytes.Contains([]byte(loaded["demo.json"]), []byte("demo.safetensors")) {
		t.Fatalf("expected injected checkpoint in UI workflow: %+v", loaded)
	}

	// BuildSDXLWorkflow
	base := map[string]any{
		"3": map[string]any{"inputs": map[string]any{"seed": 1, "steps": 20, "cfg": 7.0}},
		"4": map[string]any{"inputs": map[string]any{"ckpt_name": ""}},
		"5": map[string]any{"inputs": map[string]any{"width": 512, "height": 512}},
		"6": map[string]any{"inputs": map[string]any{"text": ""}},
		"7": map[string]any{"inputs": map[string]any{"text": ""}},
	}
	built, err := BuildSDXLWorkflow(base, GenerateParams{Prompt: "hello", Width: 832, Height: 1216}, "fallback.safetensors")
	if err != nil {
		t.Fatalf("BuildSDXLWorkflow failed: %v", err)
	}
	raw, _ := json.Marshal(built)
	if !bytes.Contains(raw, []byte("fallback.safetensors")) || !bytes.Contains(raw, []byte("hello")) {
		t.Fatalf("unexpected built workflow: %s", string(raw))
	}

	// ModelCatalogStore roundtrip
	storeDir := t.TempDir()
	store := NewModelCatalogStore()
	if err := store.Init(storeDir, map[string]ProfileOptions{
		"image": {Models: []ModelSource{{Filename: "a.safetensors", Subdir: "checkpoints", URL: "https://example.com/a"}}},
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if _, err := store.Add(CatalogModel{Filename: "b.safetensors", Subdir: "loras", URL: "https://example.com/b"}); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	reloaded := NewModelCatalogStore()
	if err := reloaded.Init(storeDir, nil); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if len(reloaded.List()) != 2 {
		t.Fatalf("expected 2 persisted models, got %d", len(reloaded.List()))
	}
	reloaded.Remove("b.safetensors")
	if len(reloaded.List()) != 1 {
		t.Fatalf("expected 1 model after remove, got %d", len(reloaded.List()))
	}
}

func TestCredentialsStorePortablePersistencePrecedenceAndMasking(t *testing.T) {
	t.Setenv("HF_TOKEN", "hf_env_fallback_1234567890")
	dir := t.TempDir()

	store := NewCredentialsStore()
	if err := store.SetDir(dir); err != nil {
		t.Fatalf("SetDir failed: %v", err)
	}

	// Empty plugin data falls back to host env when present
	tok, src := store.ResolveHFToken()
	if tok != "hf_env_fallback_1234567890" || src != "env_fallback" {
		t.Fatalf("expected env_fallback, got tok=%q src=%q", tok, src)
	}

	// Reject empty or whitespace tokens
	if _, err := store.SetHFToken("   "); err == nil {
		t.Fatalf("expected error for blank token")
	}
	if _, err := store.SetHFToken("hf_bad token"); err == nil {
		t.Fatalf("expected error for token with whitespace")
	}

	// Saving into plugin data overrides host env and masks secret
	st, err := store.SetHFToken("hf_portablePluginSecret9988")
	if err != nil {
		t.Fatalf("SetHFToken failed: %v", err)
	}
	if !st.HFTokenConfigured || st.HFTokenSource != "plugin_data" || st.HFTokenMasked != "hf_port••••9988" {
		t.Fatalf("unexpected masked status: %+v", st)
	}

	// Reload on a clean machine (no host HF_TOKEN env!) -> still resolved from portable plugin data!
	t.Setenv("HF_TOKEN", "")
	reloaded := NewCredentialsStore()
	if err := reloaded.SetDir(dir); err != nil {
		t.Fatalf("reload SetDir failed: %v", err)
	}
	tok2, src2 := reloaded.ResolveHFToken()
	if tok2 != "hf_portablePluginSecret9988" || src2 != "plugin_data" {
		t.Fatalf("expected persisted portable token, got tok=%q src=%q", tok2, src2)
	}

	// Clear removes plugin data cleanly
	cleared, err := reloaded.ClearHFToken()
	if err != nil {
		t.Fatalf("ClearHFToken failed: %v", err)
	}
	if cleared.HFTokenConfigured || cleared.HFTokenSource != "none" || cleared.HFTokenMasked != "" {
		t.Fatalf("expected cleared status, got %+v", cleared)
	}
}

func TestFreeFormModelSubdirValidationAndBundles(t *testing.T) {
	// Valid free-form subdirs
	for raw, want := range map[string]string{
		"":                   "checkpoints",
		"  ":                 "checkpoints",
		"diffusion_models":   "diffusion_models",
		"text_encoders":      "text_encoders",
		"loras\\style/anime": "loras/style/anime",
		"/":                  "checkpoints",
	} {
		got, err := NormalizeSubdir(raw)
		if raw == "/" {
			if err == nil {
				t.Fatalf("expected error for absolute slash subdir %q", raw)
			}
			continue
		}
		if err != nil || got != want {
			t.Fatalf("NormalizeSubdir(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	// Invalid traversal / absolute subdirs
	for _, bad := range []string{"../etc", "loras/../secret", "/abs/path", "C:\\models", "bad:dir"} {
		if _, err := NormalizeSubdir(bad); err == nil {
			t.Fatalf("expected NormalizeSubdir(%q) to fail", bad)
		}
	}

	dir := t.TempDir()
	store := NewModelCatalogStore()
	if err := store.Init(dir, nil); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if len(store.ListBundles()) != 0 {
		t.Fatalf("fresh install must start with 0 bundles, got %d", len(store.ListBundles()))
	}

	if _, err := store.Add(CatalogModel{Filename: "main.safetensors", Subdir: "diffusion_models", URL: "https://example.com/main.safetensors"}); err != nil {
		t.Fatalf("add diffusion model failed: %v", err)
	}
	if _, err := store.Add(CatalogModel{Filename: "enc.safetensors", Subdir: "text_encoders", URL: "https://example.com/enc.safetensors"}); err != nil {
		t.Fatalf("add text encoder failed: %v", err)
	}
	if _, err := store.Add(CatalogModel{Filename: "vae.safetensors", Subdir: "vae", URL: "https://example.com/vae.safetensors"}); err != nil {
		t.Fatalf("add vae failed: %v", err)
	}
	if _, err := store.Add(CatalogModel{Filename: "bad/name.safetensors", Subdir: "checkpoints", URL: "https://example.com/x"}); err == nil {
		t.Fatalf("expected filename with path separator to be rejected")
	}

	bundles, err := store.UpsertBundle(ModelBundle{
		Name:        "Split Architecture Suite",
		Description: "Diffusion + Encoder + VAE",
		Models:      []string{"main.safetensors", "enc.safetensors", "main.safetensors"},
	})
	if err != nil || len(bundles) != 1 || len(bundles[0].Models) != 2 {
		t.Fatalf("unexpected bundles after upsert: %+v err=%v", bundles, err)
	}

	// Reload from disk
	reloaded := NewModelCatalogStore()
	if err := reloaded.Init(dir, nil); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if len(reloaded.ListBundles()) != 1 || reloaded.ListBundles()[0].Name != "Split Architecture Suite" {
		t.Fatalf("bundles did not persist across reload: %+v", reloaded.ListBundles())
	}

	// Resolve bundle + individual model with dedup preserving order
	sources, _, names := reloaded.ResolveBundlesAndModels(ProfileOptions{}, []string{bundles[0].ID}, []string{"enc.safetensors", "vae.safetensors"})
	if len(sources) != 3 || len(names) != 3 {
		t.Fatalf("expected 3 deduplicated resolved models, got %d (%v)", len(sources), names)
	}
	if sources[0].Subdir != "diffusion_models" || sources[1].Subdir != "text_encoders" || sources[2].Subdir != "vae" {
		t.Fatalf("unexpected resolved subdirs: %+v", sources)
	}

	// Delete bundle
	afterDel := reloaded.RemoveBundle(bundles[0].ID)
	if len(afterDel) != 0 {
		t.Fatalf("expected 0 bundles after delete, got %d", len(afterDel))
	}
}
