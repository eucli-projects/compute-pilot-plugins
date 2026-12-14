package rescue

import (
	"bytes"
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
