package colab

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var reGCPRegion = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)

var gcpRegionNames = map[string]string{
	"asia-east1":              "台湾",
	"asia-east2":              "香港",
	"asia-northeast1":         "东京",
	"asia-northeast2":         "大阪",
	"asia-northeast3":         "首尔",
	"asia-south1":             "印度孟买",
	"asia-south2":             "印度德里",
	"asia-southeast1":         "新加坡",
	"asia-southeast2":         "印尼雅加达",
	"us-central1":             "美中爱荷华",
	"us-east1":                "美东南卡",
	"us-east4":                "美东弗吉尼亚",
	"us-east5":                "美东俄亥俄",
	"us-south1":               "美南达拉斯",
	"us-west1":                "美西俄勒冈",
	"us-west2":                "美西洛杉矶",
	"us-west3":                "美西盐湖城",
	"us-west4":                "美西拉斯维加斯",
	"northamerica-northeast1": "加拿大蒙特利尔",
	"northamerica-northeast2": "加拿大多伦多",
	"europe-west1":            "比利时",
	"europe-west2":            "英国伦敦",
	"europe-west3":            "德国法兰克福",
	"europe-west4":            "荷兰",
	"europe-west6":            "瑞士苏黎世",
	"europe-west8":            "意大利米兰",
	"europe-west9":            "法国巴黎",
	"europe-north1":           "芬兰",
	"europe-central2":         "波兰华沙",
	"europe-southwest1":       "西班牙马德里",
	"australia-southeast1":    "澳大利亚悉尼",
	"australia-southeast2":    "澳大利亚墨尔本",
	"southamerica-east1":      "巴西圣保罗",
	"southamerica-west1":      "智利圣地亚哥",
	"me-west1":                "以色列特拉维夫",
	"me-central1":             "卡塔尔多哈",
	"africa-south1":           "南非约翰内斯堡",
}

// ParseRegionFromRuntimeURL extracts the Google Cloud region code (e.g. "asia-east1",
// "us-central1") from a Colab runtime proxy URL such as
// "https://8080-gpu-l4-s-xxxx.asia-east1.prod.r.colab.dev".
func ParseRegionFromRuntimeURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return ""
	}
	parts := strings.Split(host, ".")
	// Typical Colab runtime host: <vm-prefix>.<gcp-region>.prod.r.colab.dev
	for i := len(parts) - 1; i >= 1; i-- {
		if parts[i] == "prod" && i >= 2 && reGCPRegion.MatchString(parts[i-1]) {
			return parts[i-1]
		}
	}
	// Fallback: inspect intermediate labels before ".colab.dev"
	if strings.HasSuffix(host, ".colab.dev") {
		for _, seg := range parts[1:] {
			if reGCPRegion.MatchString(seg) {
				return seg
			}
		}
	}
	return ""
}

// FormatRegionLabel formats a Google Cloud region code into a concise Chinese + code label
// such as "台湾 · asia-east1". Unknown valid codes fall back to the raw region code.
func FormatRegionLabel(region string) string {
	code := strings.ToLower(strings.TrimSpace(region))
	if code == "" {
		return ""
	}
	if name, ok := gcpRegionNames[code]; ok {
		return name + " · " + code
	}
	return code
}

// ReadSessionRegionFromFile inspects a google-colab-cli sessions.json file read-only
// and extracts the assigned Google Cloud region code and human-readable label for sessionName.
func ReadSessionRegionFromFile(sessionsPath, sessionName string) (string, string) {
	p := strings.TrimSpace(sessionsPath)
	if p == "" {
		return "", ""
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", ""
	}
	var sessions map[string]struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if json.Unmarshal(raw, &sessions) != nil {
		return "", ""
	}
	target := strings.TrimSpace(sessionName)
	if entry, ok := sessions[target]; ok {
		reg := ParseRegionFromRuntimeURL(entry.URL)
		return reg, FormatRegionLabel(reg)
	}
	for k, entry := range sessions {
		if strings.EqualFold(k, target) || strings.EqualFold(entry.Name, target) {
			reg := ParseRegionFromRuntimeURL(entry.URL)
			return reg, FormatRegionLabel(reg)
		}
	}
	return "", ""
}

// ReadSessionRegion locates this client's sessions.json (isolated or default ~/.config/colab-cli)
// and returns the assigned Google Cloud datacenter region code and Chinese display label.
func (c *Client) ReadSessionRegion(session string) (string, string) {
	sess := c.ResolveSession(session)
	cfgPath := strings.TrimSpace(c.cfg.ColabConfigPath)
	if cfgPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgPath = filepath.Join(home, ".config", "colab-cli", "sessions.json")
		}
	}
	return ReadSessionRegionFromFile(cfgPath, sess)
}
