package colab

import (
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRegionFromRuntimeURL(t *testing.T) {
	cases := []struct {
		url       string
		wantCode  string
		wantLabel string
	}{
		{
			url:       "https://8080-gpu-l4-s-ase1b1-abc123-b.asia-east1.prod.r.colab.dev",
			wantCode:  "asia-east1",
			wantLabel: "台湾 · asia-east1",
		},
		{
			url:       "https://8080-gpu-l4-s-ut-ass1b0-xyz-b.asia-southeast1.prod.r.colab.dev:443",
			wantCode:  "asia-southeast1",
			wantLabel: "新加坡 · asia-southeast1",
		},
		{
			url:       "https://8080-gpu-l4-s-asso1b0-xyz-b.asia-south1.prod.r.colab.dev",
			wantCode:  "asia-south1",
			wantLabel: "印度孟买 · asia-south1",
		},
		{
			url:       "https://8080-gpu-a100-hm-abc.us-central1.prod.r.colab.dev",
			wantCode:  "us-central1",
			wantLabel: "美中爱荷华 · us-central1",
		},
		{
			url:       "https://8080-gpu-g4-s-abc.us-west1.prod.r.colab.dev",
			wantCode:  "us-west1",
			wantLabel: "美西俄勒冈 · us-west1",
		},
		{
			url:       "https://8080-gpu-h100-s-abc.europe-west4.prod.r.colab.dev",
			wantCode:  "europe-west4",
			wantLabel: "荷兰 · europe-west4",
		},
		{
			url:       "https://8080-gpu-l4-s-abc.mars-north9.prod.r.colab.dev",
			wantCode:  "mars-north9",
			wantLabel: "mars-north9",
		},
		{
			url:       "https://example.com/no-region",
			wantCode:  "",
			wantLabel: "",
		},
		{
			url:       "://bad-url",
			wantCode:  "",
			wantLabel: "",
		},
		{
			url:       "",
			wantCode:  "",
			wantLabel: "",
		},
	}

	for _, tc := range cases {
		gotCode := ParseRegionFromRuntimeURL(tc.url)
		if gotCode != tc.wantCode {
			t.Fatalf("ParseRegionFromRuntimeURL(%q) = %q, want %q", tc.url, gotCode, tc.wantCode)
		}
		gotLabel := FormatRegionLabel(gotCode)
		if gotLabel != tc.wantLabel {
			t.Fatalf("FormatRegionLabel(%q) = %q, want %q", gotCode, gotLabel, tc.wantLabel)
		}
	}
}

func TestReadSessionRegionFromFile(t *testing.T) {
	dir := t.TempDir()
	sessionsPath := filepath.Join(dir, "sessions.json")
	content := `{
  "comfy": {
    "name": "comfy",
    "url": "https://8080-gpu-a100-s-demo.us-east4.prod.r.colab.dev"
  }
}`
	if err := os.WriteFile(sessionsPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write sessions.json: %v", err)
	}

	code, label := ReadSessionRegionFromFile(sessionsPath, "comfy")
	if code != "us-east4" || label != "美东弗吉尼亚 · us-east4" {
		t.Fatalf("got (%q, %q), want (us-east4, 美东弗吉尼亚 · us-east4)", code, label)
	}

	// Case-insensitive match and Client helper
	cli := NewClient(ClientConfig{ColabConfigPath: sessionsPath, SessionName: "COMFY"})
	code2, label2 := cli.ReadSessionRegion("")
	if code2 != "us-east4" || label2 != "美东弗吉尼亚 · us-east4" {
		t.Fatalf("Client.ReadSessionRegion got (%q, %q)", code2, label2)
	}

	// Missing session or missing file returns empty cleanly
	if c, l := ReadSessionRegionFromFile(sessionsPath, "nonexistent"); c != "" || l != "" {
		t.Fatalf("expected empty for missing session, got (%q, %q)", c, l)
	}
	if c, l := ReadSessionRegionFromFile(filepath.Join(dir, "missing.json"), "comfy"); c != "" || l != "" {
		t.Fatalf("expected empty for missing file, got (%q, %q)", c, l)
	}
}

func TestProperty_ParseRegionFromRuntimeURLInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121509))
	areas := []string{"us", "asia", "europe", "australia", "southamerica", "northamerica", "me", "africa"}
	dirs := []string{"east", "west", "north", "south", "central", "northeast", "southeast", "southwest"}

	for i := 0; i < 300; i++ {
		region := areas[rng.Intn(len(areas))] + "-" + dirs[rng.Intn(len(dirs))] + string(rune('1'+rng.Intn(9)))
		rawURL := "https://8080-gpu-l4-s-node" + string(rune('a'+rng.Intn(26))) + "." + region + ".prod.r.colab.dev:443"
		got := ParseRegionFromRuntimeURL(rawURL)
		if got != region {
			t.Fatalf("ParseRegionFromRuntimeURL(%q) = %q, want %q", rawURL, got, region)
		}
		lbl := FormatRegionLabel(got)
		if lbl == "" || !strings.Contains(lbl, region) {
			t.Fatalf("FormatRegionLabel(%q) = %q must include region code", got, lbl)
		}
	}
}
