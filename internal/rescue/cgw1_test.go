package rescue

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractAndRoundTripCGW1(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "rclone.conf")
	content := `
[gdrive_test]
type = drive
client_id = cid-123
client_secret = csec-456
token = {"access_token":"at","refresh_token":"rt-789"}

[gdrive_crypt]
type = crypt
remote = gdrive_test:AppRoot/rescue_enc
password = pw1
password2 = pw2
`
	if err := os.WriteFile(conf, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	oauth, err := ExtractDriveOAuth(conf, "gdrive_test")
	if err != nil || oauth.RefreshToken != "rt-789" {
		t.Fatalf("unexpected oauth: %+v (%v)", oauth, err)
	}
	rc, err := ExtractRescueCrypt(conf, "gdrive_crypt")
	if err != nil || rc.UnderlyingRemote != "gdrive_test" || rc.RemotePath != "AppRoot/rescue_enc" {
		t.Fatalf("unexpected rescue crypt: %+v (%v)", rc, err)
	}

	raw := []byte("PNG-binary-data")
	blob, err := EncryptPayload("sub/out.png", raw, rc.KeyB64)
	if err != nil {
		t.Fatalf("encrypt failed: %v", err)
	}
	name, dec, err := DecryptPayload(blob, rc.KeyB64)
	if err != nil || name != "sub/out.png" || !bytes.Equal(dec, raw) {
		t.Fatalf("decrypt mismatch: name=%q err=%v", name, err)
	}
}

func TestInspectAutoSelectAndDiscoverRcloneConfig(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "rclone.conf")
	content := `
[other_s3]
type = s3

[drive_plain]
type = drive
client_id = cid-plain
client_secret = csec-plain
token = {"refresh_token":"rt-plain"}

[drive_main]
type = drive
client_id = cid-main
client_secret = csec-main
token = {"refresh_token":"rt-main"}

[drive_main_crypt]
type = crypt
remote = drive_main:ComfyUI_Colab/rescue_vault
password = my-pass
password2 = my-salt
`
	if err := os.WriteFile(conf, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Explicit path discovery
	found, err := DiscoverRcloneConfigPath(context.Background(), "nonexistent-rclone-bin", conf)
	if err != nil || found != conf {
		t.Fatalf("explicit discover failed: found=%q err=%v", found, err)
	}

	// RCLONE_CONFIG env discovery
	t.Setenv("RCLONE_CONFIG", conf)
	foundEnv, err := DiscoverRcloneConfigPath(context.Background(), "nonexistent-rclone-bin", "")
	if err != nil || foundEnv != conf {
		t.Fatalf("env discover failed: found=%q err=%v", foundEnv, err)
	}

	// Inspection & auto-selection prefers the Drive remote paired with a Crypt remote
	insp, err := InspectRcloneConfig(conf)
	if err != nil {
		t.Fatalf("InspectRcloneConfig failed: %v", err)
	}
	if len(insp.Drives) != 2 || len(insp.Crypts) != 1 {
		t.Fatalf("unexpected inspection: %+v", insp)
	}
	dName, cName, err := AutoSelectRemotes(insp, "", "")
	if err != nil || dName != "drive_main" || cName != "drive_main_crypt" {
		t.Fatalf("unexpected auto-selection: drive=%q crypt=%q err=%v", dName, cName, err)
	}

	// Explicit preference overrides heuristic cleanly
	d2, c2, err := AutoSelectRemotes(insp, "drive_plain:", "")
	if err != nil || d2 != "drive_plain" || c2 != "" {
		t.Fatalf("unexpected explicit selection: drive=%q crypt=%q err=%v", d2, c2, err)
	}

	// Derived key matches ExtractRescueCrypt
	rc, err := ExtractRescueCrypt(conf, "drive_main_crypt")
	if err != nil {
		t.Fatalf("ExtractRescueCrypt failed: %v", err)
	}
	if rc.KeyB64 != DeriveRescueKeyB64("my-pass", "my-salt") {
		t.Fatalf("DeriveRescueKeyB64 mismatch")
	}
}
