package rescue

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const wireMagic = "CGW1"

type DriveOAuth struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

type CryptInfo struct {
	UnderlyingRemote string `json:"underlying_remote"`
	RemotePath       string `json:"remote_path"`
	KeyB64           string `json:"key_b64"`
}

func parseRcloneINI(confPath string) (map[string]map[string]string, error) {
	f, err := os.Open(confPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sections := make(map[string]map[string]string)
	var current string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			current = strings.TrimSpace(line[1 : len(line)-1])
			if _, ok := sections[current]; !ok {
				sections[current] = make(map[string]string)
			}
			continue
		}
		if current == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		sections[current][strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return sections, nil
}

// ExtractDriveOAuth extracts OAuth client credentials and refresh token for a Google Drive
// remote section in rclone.conf so remote workloads can access Drive REST API v3 directly
// in Python without installing an rclone binary on remote compute nodes.
func ExtractDriveOAuth(confPath, remoteName string) (*DriveOAuth, error) {
	remoteName = strings.TrimRight(strings.TrimSpace(remoteName), ":")
	if strings.TrimSpace(confPath) == "" || remoteName == "" {
		return nil, nil
	}
	sections, err := parseRcloneINI(confPath)
	if err != nil {
		return nil, err
	}
	sec, ok := sections[remoteName]
	if !ok {
		return nil, fmt.Errorf("remote %q not found in rclone config", remoteName)
	}
	var tok struct {
		RefreshToken string `json:"refresh_token"`
	}
	if rawTok := sec["token"]; rawTok != "" {
		if err := json.Unmarshal([]byte(rawTok), &tok); err != nil {
			return nil, fmt.Errorf("parse token json for remote %q: %w", remoteName, err)
		}
	}
	if sec["client_id"] == "" || sec["client_secret"] == "" || tok.RefreshToken == "" {
		return nil, fmt.Errorf("remote %q is missing client_id, client_secret, or refresh_token", remoteName)
	}
	return &DriveOAuth{
		ClientID:     sec["client_id"],
		ClientSecret: sec["client_secret"],
		RefreshToken: tok.RefreshToken,
	}, nil
}

// ExtractRescueCrypt reads an rclone crypt remote definition and derives an AES-256 key
// for pure-Python remote rescue encryption alongside its underlying Drive path.
func ExtractRescueCrypt(confPath, rescueRemote string) (*CryptInfo, error) {
	rescueRemote = strings.TrimRight(strings.TrimSpace(rescueRemote), ":")
	if strings.TrimSpace(confPath) == "" || rescueRemote == "" {
		return nil, nil
	}
	sections, err := parseRcloneINI(confPath)
	if err != nil {
		return nil, err
	}
	sec, ok := sections[rescueRemote]
	if !ok {
		return nil, fmt.Errorf("rescue remote %q not found in rclone config", rescueRemote)
	}
	rawTarget := sec["remote"]
	underRemote, underPath, ok := strings.Cut(rawTarget, ":")
	if !ok || strings.TrimSpace(underRemote) == "" {
		return nil, fmt.Errorf("rescue remote %q has invalid target %q", rescueRemote, rawTarget)
	}
	pw1 := sec["password"]
	pw2 := sec["password2"]
	if pw1 == "" {
		return nil, fmt.Errorf("rescue remote %q missing password", rescueRemote)
	}
	sum := sha256.Sum256([]byte(pw1 + ":" + pw2))
	return &CryptInfo{
		UnderlyingRemote: strings.TrimSpace(underRemote),
		RemotePath:       strings.Trim(strings.TrimSpace(underPath), "/"),
		KeyB64:           base64.StdEncoding.EncodeToString(sum[:]),
	}, nil
}

// EncryptPayload encrypts a relative filename + payload into the CGW1 AES-256-GCM wire format.
func EncryptPayload(origRelPath string, payload []byte, keyB64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil || len(key) != 32 {
		return nil, errors.New("invalid 32-byte rescue key")
	}
	nameBytes := []byte(filepath.ToSlash(origRelPath))
	if len(nameBytes) > 65535 {
		return nil, errors.New("filename too long")
	}
	plain := make([]byte, 2+len(nameBytes)+len(payload))
	binary.BigEndian.PutUint16(plain[0:2], uint16(len(nameBytes)))
	copy(plain[2:2+len(nameBytes)], nameBytes)
	copy(plain[2+len(nameBytes):], payload)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte(wireMagic))
	out := make([]byte, 0, len(wireMagic)+len(nonce)+len(ct))
	out = append(out, []byte(wireMagic)...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// DecryptPayload verifies and decrypts a CGW1 AES-256-GCM encrypted rescue blob.
func DecryptPayload(blob []byte, keyB64 string) (string, []byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil || len(key) != 32 {
		return "", nil, errors.New("invalid 32-byte rescue key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", nil, err
	}
	hdrLen := len(wireMagic) + gcm.NonceSize()
	if len(blob) <= hdrLen || string(blob[:len(wireMagic)]) != wireMagic {
		return "", nil, errors.New("invalid CGW1 rescue header")
	}
	nonce := blob[len(wireMagic):hdrLen]
	ct := blob[hdrLen:]
	plain, err := gcm.Open(nil, nonce, ct, []byte(wireMagic))
	if err != nil {
		return "", nil, fmt.Errorf("rescue decrypt failed: %w", err)
	}
	if len(plain) < 2 {
		return "", nil, errors.New("corrupt rescue payload")
	}
	nameLen := int(binary.BigEndian.Uint16(plain[0:2]))
	if 2+nameLen > len(plain) {
		return "", nil, errors.New("corrupt rescue filename length")
	}
	return string(plain[2 : 2+nameLen]), plain[2+nameLen:], nil
}
