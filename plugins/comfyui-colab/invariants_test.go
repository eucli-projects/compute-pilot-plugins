package comfyuicolab

import (
	"bytes"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"compute-pilot-plugins/internal/rescue"
	"compute-pilot-plugins/internal/watchdog"
	"compute-pilot-plugins/modules/comfyui"
)

func TestProperty_ValidateWorkflowFilenameInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121501))
	adversarial := []string{
		"",
		"   ",
		".",
		"..",
		"../secret.json",
		"..\\secret.json",
		"sub/dir.json",
		"sub\\dir.json",
		"/etc/passwd.json",
		"C:\\evil.json",
		"bad:name.json",
		"bad\x00name.json",
		"bad\nname.json",
		"bad\rname.json",
		"bad\x7fname.json",
		"workflow.txt",
		"workflow.json.exe",
		"a..b.json",
	}
	for _, bad := range adversarial {
		if got, err := validateWorkflowFilename(bad); err == nil {
			t.Fatalf("adversarial workflow filename %q unexpectedly accepted as %q", bad, got)
		}
	}

	alphabet := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./\\:\x00\n\t "
	for i := 0; i < 1000; i++ {
		n := rng.Intn(24) + 1
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		if rng.Intn(2) == 0 {
			b.WriteString(".json")
		}
		raw := b.String()
		got, err := validateWorkflowFilename(raw)
		if err != nil {
			continue
		}
		if got == "" || strings.ContainsAny(got, `/\:`) || strings.Contains(got, "..") || !strings.HasSuffix(strings.ToLower(got), ".json") {
			t.Fatalf("invariant violation: validateWorkflowFilename(%q) -> %q", raw, got)
		}
		for _, r := range got {
			if r < 0x20 || r == 0x7f {
				t.Fatalf("control char leaked in validateWorkflowFilename(%q) -> %q", raw, got)
			}
		}
		// Idempotence: validating an already-accepted filename must return identical output.
		again, err := validateWorkflowFilename(got)
		if err != nil || again != got {
			t.Fatalf("idempotence broken for %q -> %q (err=%v)", got, again, err)
		}
	}
}

func TestProperty_NormalizeSubdirInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121502))
	adversarial := []string{
		"/etc/passwd",
		"\\Windows\\System32",
		"C:/models",
		"D:\\models",
		"../checkpoints",
		"loras/../../evil",
		"loras/./style",
		"loras//style",
		"loras/bad\x00dir",
		"loras/bad*dir",
		"loras/bad?dir",
		"loras/bad|dir",
		"loras/bad<dir>",
	}
	for _, bad := range adversarial {
		if got, err := comfyui.NormalizeSubdir(bad); err == nil {
			t.Fatalf("adversarial subdir %q unexpectedly accepted as %q", bad, got)
		}
	}

	validTokens := []string{"checkpoints", "loras", "vae", "diffusion_models", "text_encoders", "clip", "style-v2", "nested_1"}
	for i := 0; i < 500; i++ {
		depth := rng.Intn(3) + 1
		parts := make([]string, depth)
		for d := 0; d < depth; d++ {
			parts[d] = validTokens[rng.Intn(len(validTokens))]
		}
		sep := "/"
		if rng.Intn(2) == 0 {
			sep = "\\"
		}
		raw := strings.Join(parts, sep)
		if rng.Intn(3) == 0 {
			raw = "  " + raw + "  "
		}
		norm, err := comfyui.NormalizeSubdir(raw)
		if err != nil {
			t.Fatalf("valid subdir %q unexpectedly rejected: %v", raw, err)
		}
		if strings.HasPrefix(norm, "/") || strings.Contains(norm, "\\") || strings.Contains(norm, "..") || strings.Contains(norm, ":") {
			t.Fatalf("normalized subdir violated safety invariant: %q -> %q", raw, norm)
		}
		again, err := comfyui.NormalizeSubdir(norm)
		if err != nil || again != norm {
			t.Fatalf("NormalizeSubdir not idempotent: %q -> %q (err=%v)", norm, again, err)
		}
	}

	rawAlphabet := "abc012/_-.\\:*?\"<>|\x00\n "
	for i := 0; i < 500; i++ {
		n := rng.Intn(20)
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteByte(rawAlphabet[rng.Intn(len(rawAlphabet))])
		}
		norm, err := comfyui.NormalizeSubdir(b.String())
		if err != nil {
			continue
		}
		if norm == "" || strings.HasPrefix(norm, "/") || strings.Contains(norm, "\\") || strings.Contains(norm, "..") || strings.Contains(norm, ":") {
			t.Fatalf("fuzz safety violation: NormalizeSubdir(%q) -> %q", b.String(), norm)
		}
	}
}

func TestProperty_SanitizeSessionNameInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121503))
	alphabet := "abcXYZ019-_ /\\@#中文\t\n"
	for i := 0; i < 500; i++ {
		n := rng.Intn(32)
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		raw := b.String()
		got := sanitizeSessionName(raw)
		if got == "" {
			t.Fatalf("sanitizeSessionName(%q) returned empty string", raw)
		}
		for _, r := range got {
			valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
			if !valid {
				t.Fatalf("sanitizeSessionName(%q) produced forbidden rune %q in %q", raw, r, got)
			}
		}
		if again := sanitizeSessionName(got); again != got {
			t.Fatalf("sanitizeSessionName not idempotent: %q -> %q", got, again)
		}
	}
}

func TestProperty_WatchdogEvaluateInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121504))
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 1000; i++ {
		idleTimeout := time.Duration(rng.Intn(1800)) * time.Second
		hardMax := time.Duration(rng.Intn(14400)) * time.Second
		pol := watchdog.Policy{
			IdleTimeout: idleTimeout,
			HardMax:     hardMax,
		}

		var startedAt time.Time
		if rng.Intn(10) != 0 {
			startedAt = base
		}
		nowOffset := time.Duration(rng.Intn(20000)-500) * time.Second
		now := base.Add(nowOffset)

		var lastAct time.Time
		if rng.Intn(5) != 0 {
			actOffset := time.Duration(rng.Intn(20000)-500) * time.Second
			lastAct = base.Add(actOffset)
		}
		snap := watchdog.Snapshot{
			StartedAt:      startedAt,
			LastActivityAt: lastAct,
			Now:            now,
			QueueBusy:      rng.Intn(2) == 0,
			ActiveJobs:     rng.Intn(3),
		}

		got := watchdog.Evaluate(snap, pol)

		// Invariant 1: Zero StartedAt never stops an unstarted instance.
		if snap.StartedAt.IsZero() {
			if got != watchdog.ActionKeepAlive {
				t.Fatalf("zero StartedAt must yield KeepAlive, got %s", got)
			}
			continue
		}

		// Invariant 2: HardMax ceiling overrides busy/active state to prevent runaway billing.
		if pol.HardMax > 0 && snap.Now.Sub(snap.StartedAt) >= pol.HardMax {
			if got != watchdog.ActionHardStop {
				t.Fatalf("HardMax exceeded (elapsed=%v >= %v) must yield HardStop, got %s", snap.Now.Sub(snap.StartedAt), pol.HardMax, got)
			}
			continue
		}

		// Invariant 3: Busy queue or active jobs never idle-stop before HardMax.
		if snap.QueueBusy || snap.ActiveJobs > 0 {
			if got != watchdog.ActionKeepAlive {
				t.Fatalf("busy instance (queue=%v jobs=%d) before HardMax must KeepAlive, got %s", snap.QueueBusy, snap.ActiveJobs, got)
			}
			continue
		}

		// Invariant 4: Exact idle threshold & clock-skew safety.
		ref := snap.LastActivityAt
		if ref.IsZero() {
			ref = snap.StartedAt
		}
		if pol.IdleTimeout > 0 && snap.Now.Sub(ref) >= pol.IdleTimeout {
			if got != watchdog.ActionIdleStop {
				t.Fatalf("idle exceeded (%v >= %v) must yield IdleStop, got %s", snap.Now.Sub(ref), pol.IdleTimeout, got)
			}
		} else if got != watchdog.ActionKeepAlive {
			t.Fatalf("within idle threshold (%v < %v) must KeepAlive, got %s", snap.Now.Sub(ref), pol.IdleTimeout, got)
		}
	}
}

func TestProperty_RescueCGW1RoundTripAndTamperInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121505))
	for i := 0; i < 200; i++ {
		pass := randomASCII(rng, 1+rng.Intn(24))
		salt := randomASCII(rng, rng.Intn(16))
		key := rescue.DeriveRescueKeyB64(pass, salt)
		otherKey := rescue.DeriveRescueKeyB64(pass+"x", salt)

		origRel := "sub_" + randomASCII(rng, 4) + "/" + randomASCII(rng, 8) + ".png"
		payload := make([]byte, rng.Intn(4096))
		for j := range payload {
			payload[j] = byte(rng.Intn(256))
		}

		blob, err := rescue.EncryptPayload(origRel, payload, key)
		if err != nil {
			t.Fatalf("EncryptPayload failed: %v", err)
		}
		gotName, gotPlain, err := rescue.DecryptPayload(blob, key)
		if err != nil {
			t.Fatalf("DecryptPayload failed: %v", err)
		}
		if gotName != filepath.ToSlash(origRel) || !bytes.Equal(gotPlain, payload) {
			t.Fatalf("round-trip mismatch: got name=%q len=%d, want name=%q len=%d", gotName, len(gotPlain), origRel, len(payload))
		}

		// Wrong key MUST fail decryption.
		if _, _, err := rescue.DecryptPayload(blob, otherKey); err == nil {
			t.Fatalf("DecryptPayload unexpectedly succeeded with wrong key")
		}

		// Single bit-flip at a random offset MUST fail decryption (GCM authentication).
		tampered := append([]byte(nil), blob...)
		flipIdx := rng.Intn(len(tampered))
		tampered[flipIdx] ^= 1 << uint(rng.Intn(8))
		if _, _, err := rescue.DecryptPayload(tampered, key); err == nil {
			t.Fatalf("tampered CGW1 blob (bit flip at %d/%d) unexpectedly decrypted", flipIdx, len(tampered))
		}
	}
}

func randomASCII(rng *rand.Rand, n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789_-"
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[rng.Intn(len(chars))]
	}
	return string(b)
}
