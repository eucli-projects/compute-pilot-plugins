package colab

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"compute-pilot-plugins/internal/rescue"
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
	if h100.PerfScore < g4.PerfScore || g4.PerfScore <= a100.PerfScore || a100.PerfScore <= l4.PerfScore || l4.PerfScore <= t4.PerfScore || t4.PerfScore <= cpu.PerfScore {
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

func TestTunnelSpecWithForwards_ForwardsMultiplePortsOnSingleSSH(t *testing.T) {
	cli := NewClient(ClientConfig{
		ColabBin:        "colab",
		SSHBin:          "ssh",
		AuthMode:        "adc",
		ColabConfigPath: "/tmp/sessions.json",
		SessionName:     "comfy",
	})
	spec := cli.BuildTunnelSpecWithForwards(
		"comfy",
		"http://127.0.0.1:18188",
		8188,
		PortForward{LocalAddr: "127.0.0.1:19199", RemotePort: 18199},
	)
	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "-L 127.0.0.1:18188:127.0.0.1:8188") {
		t.Fatalf("missing ComfyUI port forward in SSH args: %s", joined)
	}
	if !strings.Contains(joined, "-L 127.0.0.1:19199:127.0.0.1:18199") {
		t.Fatalf("missing model agent port forward in SSH args: %s", joined)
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

func TestIsolatedADCClientArgsEnvAndTunnelProxyCommand(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "C:/legacy/should-not-leak.json")

	base := NewClient(ClientConfig{
		ColabBin:    "colab",
		SSHBin:      "ssh",
		SSHHost:     "colab-default-8188",
		SessionName: "comfy",
	})
	credPath := filepath.Join(t.TempDir(), "acc-1", "credentials.json")
	sessPath := filepath.Join(t.TempDir(), "acc-1", "sessions.json")
	iso := base.WithIsolatedADC(credPath, sessPath)

	gotArgs := iso.baseArgs("usage")
	wantArgs := []string{"--auth", "adc", "--config", sessPath, "usage"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("isolated baseArgs mismatch:\ngot:  %v\nwant: %v", gotArgs, wantArgs)
	}

	env := iso.cmdEnv()
	matches := 0
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "GOOGLE_APPLICATION_CREDENTIALS=") {
			matches++
			if kv != "GOOGLE_APPLICATION_CREDENTIALS="+credPath {
				t.Fatalf("unexpected injected GOOGLE_APPLICATION_CREDENTIALS: %s", kv)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("expected exactly 1 GOOGLE_APPLICATION_CREDENTIALS entry, got %d", matches)
	}

	// Even for default session & port 8188, isolated ADC client MUST NOT fall back to SSH alias!
	spec := iso.BuildTunnelSpec("comfy", "http://127.0.0.1:8188", 8188)
	joined := strings.Join(spec.Args, " ")
	if slices.Contains(spec.Args, "colab-default-8188") {
		t.Fatalf("isolated client must bypass SSHHost alias, got: %v", spec.Args)
	}
	if !strings.Contains(joined, "--auth adc") || !strings.Contains(joined, "--config ") || !strings.Contains(joined, "ssh --proxy-mode -s comfy") {
		t.Fatalf("isolated tunnel ProxyCommand missing --auth/--config flags: %s", joined)
	}
	if !slices.Contains(spec.Env, "GOOGLE_APPLICATION_CREDENTIALS="+credPath) {
		t.Fatalf("isolated tunnel spec missing GOOGLE_APPLICATION_CREDENTIALS in Env")
	}
}

func TestParseWhoAmIText(t *testing.T) {
	raw := "Auth provider: adc\nEmail:         ultra@example.com\nAudience:      test-aud\nExpires in:    59m\nScopes:\n  - openid\n  - https://www.googleapis.com/auth/colaboratory\n"
	info := ParseWhoAmIText(raw)
	if info.AuthProvider != "adc" || info.Email != "ultra@example.com" || len(info.Scopes) != 2 {
		t.Fatalf("unexpected whoami parse: %+v", info)
	}
}

func TestAccountStoreCRUDDedupZeroSecretLeakAndAggregation(t *testing.T) {
	dir := t.TempDir()
	store := NewAccountStore()
	if err := store.SetDir(dir); err != nil {
		t.Fatalf("SetDir failed: %v", err)
	}

	secret1 := "refresh-secret-pro-111"
	acc1, updated, err := store.UpsertAuthorizedUser(AuthorizedUserCredentials{
		ClientID:     "cid-demo",
		ClientSecret: "csec-demo",
		RefreshToken: secret1,
	}, AccountMeta{
		Label:  "Pro 主号",
		Email:  "pro@example.com",
		Tier:   "Pro",
		Source: "system_import",
	})
	if err != nil || updated || !acc1.IsDefault {
		t.Fatalf("unexpected first upsert: acc=%+v updated=%v err=%v", acc1, updated, err)
	}

	secret2 := "refresh-secret-ultra-222"
	acc2, updated2, err := store.UpsertAuthorizedUser(AuthorizedUserCredentials{
		ClientID:     "cid-demo",
		ClientSecret: "csec-demo",
		RefreshToken: secret2,
	}, AccountMeta{
		Label:  "Ultra 2000",
		Email:  "ultra@example.com",
		Tier:   "Ultra",
		Source: "oauth_web",
	})
	if err != nil || updated2 || acc2.IsDefault {
		t.Fatalf("unexpected second upsert: acc=%+v updated=%v err=%v", acc2, updated2, err)
	}

	// Re-authorizing same email (case-insensitive) updates credentials without duplicating card
	acc2Refreshed, wasUpdated, err := store.UpsertAuthorizedUser(AuthorizedUserCredentials{
		ClientID:     "cid-demo",
		ClientSecret: "csec-demo",
		RefreshToken: "refresh-secret-ultra-333",
	}, AccountMeta{
		Label: "Ultra 20x",
		Email: "ULTRA@example.com",
	})
	if err != nil || !wasUpdated || acc2Refreshed.ID != acc2.ID || acc2Refreshed.Label != "Ultra 20x" {
		t.Fatalf("expected email dedup update, got acc=%+v updated=%v err=%v", acc2Refreshed, wasUpdated, err)
	}
	if store.Count() != 2 {
		t.Fatalf("expected 2 accounts after dedup, got %d", store.Count())
	}

	// Save per-account balances and verify aggregate sum
	_ = store.SaveUsage(acc1.ID, UsageInfo{Balance: 198.5, HasBalance: true, HourlyRate: 0, HasRate: true}, "")
	_ = store.SaveUsage(acc2.ID, UsageInfo{Balance: 2000.0, HasBalance: true, HourlyRate: 5.5, HasRate: true}, "")

	totBal, hasBal, totRate, hasRate := store.AggregateUsage()
	if !hasBal || totBal != 2198.5 || !hasRate || totRate != 5.5 {
		t.Fatalf("unexpected aggregate usage: bal=%v (%v) rate=%v (%v)", totBal, hasBal, totRate, hasRate)
	}

	// accounts.json metadata MUST NEVER contain refresh_token or client_secret!
	metaBytes, err := os.ReadFile(filepath.Join(dir, "accounts", "accounts.json"))
	if err != nil {
		t.Fatalf("read accounts.json: %v", err)
	}
	metaStr := string(metaBytes)
	for _, forbidden := range []string{secret1, secret2, "refresh-secret-ultra-333", "csec-demo"} {
		if strings.Contains(metaStr, forbidden) {
			t.Fatalf("accounts.json leaked secret %q!", forbidden)
		}
	}

	// Switch default to acc2, reload from disk, and verify isolated runtime paths
	if _, err := store.UpdateMeta(acc2.ID, "", "", true); err != nil {
		t.Fatalf("UpdateMeta set default: %v", err)
	}
	reloaded := NewAccountStore()
	if err := reloaded.SetDir(dir); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	def, ok := reloaded.Default()
	if !ok || def.ID != acc2.ID {
		t.Fatalf("expected reloaded default %s, got %+v", acc2.ID, def)
	}
	_, rt, err := reloaded.ResolveRuntime("")
	if err != nil || !strings.HasSuffix(rt.CredentialsPath, "credentials.json") || !strings.HasSuffix(rt.SessionsPath, "sessions.json") {
		t.Fatalf("unexpected resolved runtime: %+v err=%v", rt, err)
	}

	// Deleting current default promotes remaining account and removes credential directory
	if err := reloaded.Delete(acc2.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "accounts", acc2.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected deleted account dir removed, stat err=%v", err)
	}
	defAfter, ok := reloaded.Default()
	if !ok || defAfter.ID != acc1.ID {
		t.Fatalf("expected acc1 promoted to default, got %+v", defAfter)
	}
}

func TestOAuthFlowManagerPKCEStartAndExchange(t *testing.T) {
	var capturedChallenge string
	var capturedVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			capturedVerifier = r.FormValue("code_verifier")
			if r.FormValue("code") != "good-auth-code" || r.FormValue("redirect_uri") != RemoteOAuthRedirectURI {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad code"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.test-access",
				"refresh_token": "1//test-refresh-token",
			})
		case "/tokeninfo":
			if r.URL.Query().Get("access_token") != "ya29.test-access" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"email": "ultra2000@example.com"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewOAuthFlowManager()
	mgr.httpClient = srv.Client()
	mgr.tokenInfoURL = srv.URL + "/tokeninfo"
	mgr.configLoader = func(context.Context, string) (OAuthClientConfig, error) {
		return OAuthClientConfig{
			ClientID:     "client-id-1",
			ClientSecret: "client-secret-1",
			AuthURI:      "https://accounts.google.com/o/oauth2/auth",
			TokenURI:     srv.URL + "/token",
		}, nil
	}

	started, err := mgr.StartFlow(context.Background(), "colab")
	if err != nil {
		t.Fatalf("StartFlow failed: %v", err)
	}
	parsed, err := url.Parse(started.AuthURL)
	if err != nil {
		t.Fatalf("parse auth_url: %v", err)
	}
	q := parsed.Query()
	capturedChallenge = q.Get("code_challenge")
	if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != RemoteOAuthRedirectURI || q.Get("access_type") != "offline" {
		t.Fatalf("unexpected auth_url query: %v", q)
	}

	// Wrong code must fail cleanly without consuming the pending flow
	if _, _, err := mgr.ExchangeCode(context.Background(), started.FlowID, "wrong-code"); err == nil {
		t.Fatalf("expected error for wrong auth code")
	}

	// Correct code succeeds, verifies PKCE S256 digest match, and fetches email
	creds, email, err := mgr.ExchangeCode(context.Background(), started.FlowID, "good-auth-code")
	if err != nil {
		t.Fatalf("ExchangeCode failed: %v", err)
	}
	h := sha256.Sum256([]byte(capturedVerifier))
	if base64.RawURLEncoding.EncodeToString(h[:]) != capturedChallenge {
		t.Fatalf("PKCE code_verifier did not match S256 code_challenge")
	}
	if creds.Type != "authorized_user" || creds.RefreshToken != "1//test-refresh-token" || email != "ultra2000@example.com" {
		t.Fatalf("unexpected exchanged creds/email: %+v email=%q", creds, email)
	}

	// Replaying consumed flowID must fail
	if _, _, err := mgr.ExchangeCode(context.Background(), started.FlowID, "good-auth-code"); err == nil {
		t.Fatalf("expected consumed flowID to reject replay")
	}
}

func TestDriveConfigStoreImportManualSSHKeyAndZeroSecretLeak(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "sample_rclone.conf")
	origConf := `[my_drive]
type = drive
client_id = cid-secret-123456789
client_secret = csec-ultra-secret-value
token = {"access_token":"at","refresh_token":"1//rt-super-secret-token"}

[my_drive_crypt]
type = crypt
remote = my_drive:ComfyUI_Colab/rescue_vault
password = enc-pass-value
password2 = enc-salt-value
`
	if err := os.WriteFile(confPath, []byte(origConf), 0o600); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(dir, "plugin_data")
	store := NewDriveConfigStore()
	if err := store.SetDir(dataDir); err != nil {
		t.Fatalf("SetDir failed: %v", err)
	}

	res, err := store.ImportFromRcloneConfig(context.Background(), "nonexistent-rclone", confPath, "", "", "ComfyUI_Colab")
	if err != nil {
		t.Fatalf("ImportFromRcloneConfig failed: %v", err)
	}
	if res.SelectedDrive != "my_drive" || res.SelectedRescue != "my_drive_crypt" || !res.SSHKeyCreated {
		t.Fatalf("unexpected import result: %+v", res)
	}

	// Verify rclone.conf was read-only (untouched)
	afterConf, err := os.ReadFile(confPath)
	if err != nil || string(afterConf) != origConf {
		t.Fatalf("rclone.conf was unexpectedly modified")
	}

	// Reload from disk and verify masked Status never leaks raw secrets
	reloaded := NewDriveConfigStore()
	if err := reloaded.SetDir(dataDir); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	st := reloaded.Status("ComfyUI_Colab", false, false, false)
	stJSON, _ := json.Marshal(st)
	stStr := string(stJSON)
	for _, secret := range []string{"csec-ultra-secret-value", "1//rt-super-secret-token", "enc-pass-value", "enc-salt-value", "OPENSSH PRIVATE KEY"} {
		if strings.Contains(stStr, secret) {
			t.Fatalf("DriveConfigStatus leaked secret %q: %s", secret, stStr)
		}
	}
	if !st.DriveConfigured || st.DriveSource != "plugin_data" || !st.RescueConfigured || st.RescueSource != "plugin_data" || !st.SSHKeyConfigured || st.SSHKeySource != "plugin_data" {
		t.Fatalf("unexpected DriveConfigStatus: %+v", st)
	}

	// Verify pure-Go generated OpenSSH Ed25519 private key is accepted by real ssh-keygen (when installed)
	keyPath, pubPath, ok := reloaded.PortableSSHKeyPaths()
	if !ok {
		t.Fatalf("expected portable SSH keypair to exist")
	}
	if sshKeygen, lookErr := exec.LookPath("ssh-keygen"); lookErr == nil {
		out, kErr := exec.Command(sshKeygen, "-y", "-f", keyPath).CombinedOutput()
		if kErr != nil {
			t.Fatalf("ssh-keygen rejected generated Ed25519 private key: %v\n%s", kErr, string(out))
		}
		pubRaw, _ := os.ReadFile(pubPath)
		derivedFields := strings.Fields(string(out))
		savedFields := strings.Fields(string(pubRaw))
		if len(derivedFields) < 2 || len(savedFields) < 2 || derivedFields[0] != savedFields[0] || derivedFields[1] != savedFields[1] {
			t.Fatalf("derived public key mismatch:\nderived: %s\nsaved:   %s", string(out), string(pubRaw))
		}
	}

	// Verify Client.WithSSHIdentity wires both private/public key and UserKnownHostsFile
	baseCli := NewClient(ClientConfig{ColabBin: "colab", SSHBin: "ssh", SSHHost: "legacy-alias", SessionName: "comfy"})
	portCli := baseCli.WithSSHIdentity(keyPath, pubPath)
	spec := portCli.BuildTunnelSpec("comfy", "http://127.0.0.1:18188", 8188)
	joined := strings.Join(spec.Args, " ")
	if slices.Contains(spec.Args, "legacy-alias") {
		t.Fatalf("WithSSHIdentity must bypass SSHHost alias: %v", spec.Args)
	}
	if !strings.Contains(joined, "IdentitiesOnly=yes") || !strings.Contains(joined, "UserKnownHostsFile=") || !strings.Contains(joined, filepath.ToSlash(pubPath)) {
		t.Fatalf("unexpected portable SSH tunnel args: %s", joined)
	}

	// Manual update changes drive_root without dropping OAuth, then Clear removes drive_config.json
	if err := reloaded.UpdateManual(DriveConfigManualUpdate{DriveRoot: "MyCustomRoot"}); err != nil {
		t.Fatalf("UpdateManual drive_root failed: %v", err)
	}
	if reloaded.EffectiveDriveRoot("ComfyUI_Colab") != "MyCustomRoot" || reloaded.DriveOAuth() == nil {
		t.Fatalf("UpdateManual broke existing DriveOAuth or failed to update DriveRoot")
	}
	if err := reloaded.Clear(); err != nil {
		t.Fatalf("Clear failed: %v", err)
	}
	if reloaded.DriveOAuth() != nil || reloaded.RescueCrypt() != nil {
		t.Fatalf("expected DriveOAuth and RescueCrypt nil after Clear")
	}
	// Portable SSH key stays intact after clearing Drive credentials
	if _, _, stillOK := reloaded.PortableSSHKeyPaths(); !stillOK {
		t.Fatalf("expected portable SSH keypair to remain intact after Clear")
	}
}

func TestPureGoScanDriveAndPullEncryptedRescueWithOAuth(t *testing.T) {
	rescueKey := rescue.DeriveRescueKeyB64("pw-demo", "salt-demo")
	encBlob, err := rescue.EncryptPayload("2026-12-15/recovered_art.png", []byte("PNG-RESCUED-BYTES"), rescueKey)
	if err != nil {
		t.Fatalf("EncryptPayload failed: %v", err)
	}

	deletedIDs := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ya29.mock-drive-token"})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			q := r.URL.Query().Get("q")
			items := []driveItem{}
			switch {
			case strings.Contains(q, "'root' in parents") && strings.Contains(q, "name = 'ComfyUI_Colab'"):
				items = []driveItem{{ID: "dir_root", Name: "ComfyUI_Colab", MimeType: "application/vnd.google-apps.folder"}}
			case strings.Contains(q, "'dir_root' in parents") && strings.Contains(q, "name = 'env'"):
				items = []driveItem{{ID: "dir_env", Name: "env", MimeType: "application/vnd.google-apps.folder"}}
			case strings.Contains(q, "'dir_env' in parents") && strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'"):
				items = []driveItem{{ID: "dir_img", Name: "image", MimeType: "application/vnd.google-apps.folder"}}
			case strings.Contains(q, "'dir_img' in parents") && strings.Contains(q, "mimeType != 'application/vnd.google-apps.folder'"):
				items = []driveItem{
					{ID: "f_latest", Name: "latest.json", Size: "40"},
					{ID: "f_tar", Name: "comfy_2026-12-13.tar", Size: "1234567", ModifiedTime: "2026-12-13T10:00:00Z"},
				}
			case strings.Contains(q, "'dir_root' in parents") && strings.Contains(q, "name = 'rescue_vault'"):
				items = []driveItem{{ID: "dir_vault", Name: "rescue_vault", MimeType: "application/vnd.google-apps.folder"}}
			case strings.Contains(q, "'dir_vault' in parents") && strings.Contains(q, "name = 'rescue'"):
				items = []driveItem{{ID: "dir_rescue", Name: "rescue", MimeType: "application/vnd.google-apps.folder"}}
			case strings.Contains(q, "'dir_rescue' in parents") && strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'"):
				if !deletedIDs["dir_stamp"] {
					items = []driveItem{{ID: "dir_stamp", Name: "20261215_060000", MimeType: "application/vnd.google-apps.folder"}}
				}
			case strings.Contains(q, "'dir_stamp' in parents") && strings.Contains(q, "mimeType != 'application/vnd.google-apps.folder'"):
				if !deletedIDs["f_cenc"] {
					items = []driveItem{{ID: "f_cenc", Name: "abc123.cenc", Size: "128"}}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": items})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/f_latest":
			_, _ = w.Write([]byte(`{"latest":"comfy_2026-12-13.tar"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/f_cenc":
			_, _ = w.Write(encBlob)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			deletedIDs[id] = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origTok, origFiles := driveOAuthTokenURL, driveFilesBaseURL
	driveOAuthTokenURL = srv.URL + "/oauth/token"
	driveFilesBaseURL = srv.URL + "/drive/v3/files"
	defer func() {
		driveOAuthTokenURL = origTok
		driveFilesBaseURL = origFiles
	}()

	oauth := &rescue.DriveOAuth{ClientID: "cid", ClientSecret: "csec", RefreshToken: "rt"}
	snap, err := ScanGoogleDriveWithOAuth(context.Background(), oauth, "ComfyUI_Colab")
	if err != nil {
		t.Fatalf("ScanGoogleDriveWithOAuth failed: %v", err)
	}
	if len(snap.Profiles) != 1 || snap.Profiles[0].Profile != "image" || snap.Profiles[0].Latest != "comfy_2026-12-13.tar" || len(snap.Profiles[0].Bundles) != 1 || !snap.Profiles[0].Bundles[0].IsLatest {
		t.Fatalf("unexpected DriveScanSnapshot: %+v", snap)
	}

	rescuedDir := filepath.Join(t.TempDir(), "rescued")
	res, err := PullEncryptedRescueWithOAuth(context.Background(), oauth, &rescue.CryptInfo{
		UnderlyingRemote: "drive",
		RemotePath:       "ComfyUI_Colab/rescue_vault",
		KeyB64:           rescueKey,
	}, rescuedDir)
	if err != nil {
		t.Fatalf("PullEncryptedRescueWithOAuth failed: %v", err)
	}
	if res["pulled_count"] != 1 {
		t.Fatalf("expected pulled_count=1, got %+v", res)
	}
	gotBytes, err := os.ReadFile(filepath.Join(rescuedDir, "2026-12-15", "recovered_art.png"))
	if err != nil || string(gotBytes) != "PNG-RESCUED-BYTES" {
		t.Fatalf("decrypted rescue output mismatch: bytes=%q err=%v", string(gotBytes), err)
	}
	if !deletedIDs["f_cenc"] || !deletedIDs["dir_stamp"] {
		t.Fatalf("expected remote .cenc and empty timestamp subfolder deleted, got %+v", deletedIDs)
	}
}
