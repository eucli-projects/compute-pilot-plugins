package versioning

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var semverRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

type Manifest struct {
	Latest  string   `json:"latest"`
	History []string `json:"history"`
}

func NextPatch(current string) (string, error) {
	current = strings.TrimSpace(current)
	if current == "" {
		return "v1.0.0", nil
	}
	m := semverRe.FindStringSubmatch(current)
	if m == nil {
		return "", fmt.Errorf("invalid semver %q", current)
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	return fmt.Sprintf("v%d.%d.%d", maj, min, pat+1), nil
}

func BundleName(profile, version string) string {
	v := strings.TrimSpace(version)
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return fmt.Sprintf("%s-%s.tar", strings.TrimSpace(profile), v)
}

func Publish(m Manifest, newBundle string, keep int) (Manifest, []string) {
	if keep <= 0 {
		keep = 3
	}
	filtered := make([]string, 0, len(m.History)+1)
	filtered = append(filtered, newBundle)
	for _, h := range m.History {
		if h != "" && h != newBundle {
			filtered = append(filtered, h)
		}
	}
	var pruned []string
	if len(filtered) > keep {
		pruned = append(pruned, filtered[keep:]...)
		filtered = filtered[:keep]
	}
	return Manifest{Latest: newBundle, History: filtered}, pruned
}
