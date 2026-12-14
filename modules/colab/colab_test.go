package colab

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHardwareCatalogCompleteAndVerified(t *testing.T) {
	cat := HardwareCatalog()
	expected := []string{"L4", "T4", "A100", "G4", "H100", "V5E1", "V6E1", "CPU"}
	if len(cat) != len(expected) {
		t.Fatalf("expected %d accelerators, got %d", len(expected), len(cat))
	}
	for _, id := range expected {
		spec, ok := LookupHardware(id)
		if !ok {
			t.Fatalf("missing accelerator %q in catalog", id)
		}
		if spec.DisplayName == "" || spec.ArchName == "" || spec.Architecture == "" || spec.ArchNote == "" ||
			spec.PeakCompute == "" || spec.VRAM == "" || spec.Precision == "" ||
			spec.PerfScore <= 0 || spec.PerfScore > 100 || spec.PerfTier == "" ||
			spec.ValueScore <= 0 || spec.ValueScore > 100 || spec.ValueLabel == "" {
			t.Fatalf("incomplete hardware metadata for %q: %+v", id, spec)
		}
	}
	// Sanity-check relative performance ordering across GPUs & CPU
	h100, _ := LookupHardware("H100")
	g4, _ := LookupHardware("G4")
	a100, _ := LookupHardware("A100")
	l4, _ := LookupHardware("L4")
	t4, _ := LookupHardware("T4")
	cpu, _ := LookupHardware("CPU")
	if !(h100.PerfScore >= g4.PerfScore && g4.PerfScore > a100.PerfScore && a100.PerfScore > l4.PerfScore && l4.PerfScore > t4.PerfScore && t4.PerfScore > cpu.PerfScore) {
		t.Fatalf("unexpected GPU/CPU performance score ranking: H100=%d G4=%d A100=%d L4=%d T4=%d CPU=%d",
			h100.PerfScore, g4.PerfScore, a100.PerfScore, l4.PerfScore, t4.PerfScore, cpu.PerfScore)
	}
	// Alias lookup checks
	if spec, ok := LookupHardware("tpu-v5e-1"); !ok || spec.ID != "V5E1" {
		t.Fatalf("expected tpu-v5e-1 alias -> V5E1, got %+v (%v)", spec, ok)
	}
	if spec, ok := LookupHardware("trillium"); !ok || spec.ID != "V6E1" {
		t.Fatalf("expected trillium alias -> V6E1, got %+v (%v)", spec, ok)
	}
}

func TestBuildNewArgsForGPUTPUCPUAndHighMem(t *testing.T) {
	// GPU + high-mem supported (G4)
	args, spec, err := BuildNewArgs("s1", "G4", true)
	if err != nil || spec.ID != "G4" {
		t.Fatalf("G4 failed: %v %+v", err, spec)
	}
	if !slices.Equal(args, []string{"new", "-s", "s1", "--gpu", "G4", "--high-mem"}) {
		t.Fatalf("unexpected G4 args: %v", args)
	}

	// GPU single-shape (L4 ignores --high-mem)
	args, _, err = BuildNewArgs("s2", "L4", true)
	if err != nil {
		t.Fatalf("L4 failed: %v", err)
	}
	if !slices.Equal(args, []string{"new", "-s", "s2", "--gpu", "L4"}) {
		t.Fatalf("expected L4 to omit --high-mem, got: %v", args)
	}

	// TPU passes --tpu (NOT --gpu!)
	args, spec, err = BuildNewArgs("tpu1", "V6E1", true)
	if err != nil || spec.Kind != "TPU" || spec.CUDACompatible {
		t.Fatalf("V6E1 failed: %v %+v", err, spec)
	}
	if !slices.Equal(args, []string{"new", "-s", "tpu1", "--tpu", "V6E1"}) {
		t.Fatalf("unexpected TPU args: %v", args)
	}

	// CPU omits --gpu/--tpu and supports --high-mem
	args, spec, err = BuildNewArgs("cpu1", "CPU", true)
	if err != nil || spec.Kind != "CPU" {
		t.Fatalf("CPU failed: %v %+v", err, spec)
	}
	if !slices.Equal(args, []string{"new", "-s", "cpu1", "--high-mem"}) {
		t.Fatalf("unexpected CPU args: %v", args)
	}

	// Unknown hardware rejected cleanly
	if _, _, err := BuildNewArgs("x", "UNKNOWN_GPU", false); err == nil {
		t.Fatalf("expected error for unknown hardware")
	}
}

func TestTunnelSpecUsesAliasOnlyForDefaultSessionAndPort(t *testing.T) {
	cli := NewClient(ClientConfig{
		ColabBin:    "colab",
		SSHBin:      "ssh",
		SSHHost:     "colab-default-8188",
		SessionName: "comfy",
	})

	primary := cli.BuildTunnelSpec("comfy", "http://127.0.0.1:8188", 8188)
	if !slices.Contains(primary.Args, "colab-default-8188") {
		t.Fatalf("expected SSH alias for default session/port: %v", primary.Args)
	}

	secondary := cli.BuildTunnelSpec("comfy-inst-2", "http://127.0.0.1:8190", 8188)
	joined := strings.Join(secondary.Args, " ")
	if !strings.Contains(joined, "ProxyCommand=") || !strings.Contains(joined, "127.0.0.1:8190:127.0.0.1:8188") {
		t.Fatalf("expected portable ProxyCommand for secondary instance: %s", joined)
	}
}

func TestParseUsageTextAndPersistentLedger(t *testing.T) {
	raw := "Tier: Pro\nBalance: 198.50 compute units\nUsage rate: 2.73/hr\nActive assignments: 1\n"
	u := ParseUsageText(raw)
	if !u.HasBalance || u.Balance != 198.5 || !u.HasRate || u.HourlyRate != 2.73 || u.ActiveCount != 1 {
		t.Fatalf("unexpected usage parse: %+v", u)
	}

	dir := t.TempDir()
	store := NewLedgerStore()
	if err := store.SetDir(dir); err != nil {
		t.Fatalf("SetDir failed: %v", err)
	}
	store.SaveUsage(u)

	startBal, endBal, actual := 198.5, 197.64, 0.86
	store.RecordStarted(LedgerRecord{
		InstanceID:   "primary",
		SessionName:  "comfy",
		Hardware:     "L4",
		StartedAt:    time.Now().UTC().Format(time.RFC3339),
		StartBalance: &startBal,
	})
	store.RecordStopped("primary", time.Now().UTC().Format(time.RFC3339), 1200, &endBal, 0.91, &actual, "user_stop")

	reloaded := NewLedgerStore()
	if err := reloaded.SetDir(dir); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	recs, sum := reloaded.List()
	if len(recs) != 1 || sum.TotalActualCU != 0.86 || reloaded.LastUsage() == nil || reloaded.LastUsage().Balance != 198.5 {
		t.Fatalf("unexpected reloaded ledger: recs=%+v sum=%+v", recs, sum)
	}

	// Regression: zero balance/rate with HasBalance/HasRate=true must serialize explicitly (never omitted)
	zeroUsage := ParseUsageText("Balance: 0.00 compute units\nUsage rate: 0.00/hr\n")
	if !zeroUsage.HasBalance || !zeroUsage.HasRate {
		t.Fatalf("expected zero usage flags true: %+v", zeroUsage)
	}
	encoded, err := json.Marshal(zeroUsage)
	if err != nil {
		t.Fatalf("marshal zeroUsage: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(encoded, &rawMap); err != nil {
		t.Fatalf("unmarshal rawMap: %v", err)
	}
	if _, ok := rawMap["balance"]; !ok {
		t.Fatalf("expected balance key present when 0, got: %s", string(encoded))
	}
	if _, ok := rawMap["hourly_rate"]; !ok {
		t.Fatalf("expected hourly_rate key present when 0, got: %s", string(encoded))
	}
}
