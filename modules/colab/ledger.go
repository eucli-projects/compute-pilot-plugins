package colab

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	reBalance = regexp.MustCompile(`(?i)balance:\s*([0-9]+(?:\.[0-9]+)?)`)
	reRate    = regexp.MustCompile(`(?i)usage\s+rate:\s*([0-9]+(?:\.[0-9]+)?)`)
	reActive  = regexp.MustCompile(`(?i)active\s+assignments:\s*([0-9]+)`)
)

// UsageInfo holds parsed Colab compute-unit balance and active burn rate.
type UsageInfo struct {
	Raw         string  `json:"raw"`
	Balance     float64 `json:"balance"`
	HasBalance  bool    `json:"has_balance"`
	HourlyRate  float64 `json:"hourly_rate"`
	HasRate     bool    `json:"has_rate"`
	ActiveCount int     `json:"active_count"`
	CheckedAt   string  `json:"checked_at,omitempty"`
}

func ParseUsageText(raw string) UsageInfo {
	info := UsageInfo{
		Raw:       strings.TrimSpace(raw),
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if m := reBalance.FindStringSubmatch(raw); len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			info.Balance = v
			info.HasBalance = true
		}
	}
	if m := reRate.FindStringSubmatch(raw); len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			info.HourlyRate = v
			info.HasRate = true
		}
	}
	if m := reActive.FindStringSubmatch(raw); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			info.ActiveCount = v
		}
	}
	return info
}

// LedgerRecord persists one Colab launch session and its measured/estimated CU spend.
type LedgerRecord struct {
	ID             string   `json:"id"`
	InstanceID     string   `json:"instance_id"`
	SessionName    string   `json:"session_name"`
	AccountID      string   `json:"account_id,omitempty"`
	AccountLabel   string   `json:"account_label,omitempty"`
	AccountEmail   string   `json:"account_email,omitempty"`
	Profile        string   `json:"profile,omitempty"`
	Hardware       string   `json:"hardware,omitempty"`
	HighMem        bool     `json:"high_mem,omitempty"`
	Region         string   `json:"region,omitempty"`
	RegionLabel    string   `json:"region_label,omitempty"`
	LocalURL       string   `json:"local_url,omitempty"`
	SelectedModels []string `json:"selected_models,omitempty"`
	Status         string   `json:"status"` // "running" | "stopped" | "failed"
	StartedAt      string   `json:"started_at"`
	EndedAt        string   `json:"ended_at,omitempty"`
	DurationSec    int64    `json:"duration_sec"`
	StartBalance   *float64 `json:"start_balance,omitempty"`
	EndBalance     *float64 `json:"end_balance,omitempty"`
	HourlyRate     *float64 `json:"hourly_rate,omitempty"`
	EstimatedCost  float64  `json:"estimated_cost"`
	ActualCost     *float64 `json:"actual_cost,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

type LedgerSummary struct {
	TotalSessions    int     `json:"total_sessions"`
	TotalDurationSec int64   `json:"total_duration_sec"`
	TotalActualCU    float64 `json:"total_actual_cu"`
	TotalEstimatedCU float64 `json:"total_estimated_cu"`
}

// LedgerStore provides thread-safe atomic persistence for Colab usage cache and launch/spend history.
type LedgerStore struct {
	mu        sync.Mutex
	dataDir   string
	records   []LedgerRecord
	lastUsage *UsageInfo
}

func NewLedgerStore() *LedgerStore {
	return &LedgerStore{}
}

func (s *LedgerStore) SetDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "ledger.json")); err == nil {
		var recs []LedgerRecord
		if json.Unmarshal(raw, &recs) == nil {
			s.records = recs
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "usage_cache.json")); err == nil {
		var u UsageInfo
		if json.Unmarshal(raw, &u) == nil {
			s.lastUsage = &u
		}
	}
	return nil
}

func (s *LedgerStore) saveLedgerLocked() {
	if s.dataDir == "" {
		return
	}
	raw, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(s.dataDir, "ledger.json")
	if os.WriteFile(path+".tmp", append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

func (s *LedgerStore) SaveUsage(u UsageInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := u
	s.lastUsage = &cp
	if s.dataDir == "" {
		return
	}
	raw, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(s.dataDir, "usage_cache.json")
	if os.WriteFile(path+".tmp", append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

func (s *LedgerStore) LastUsage() *UsageInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastUsage == nil {
		return nil
	}
	cp := *s.lastUsage
	return &cp
}

func (s *LedgerStore) RecordStarted(rec LedgerRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec.ID = time.Now().UTC().Format("20060102150405") + "-" + rec.InstanceID
	rec.Status = "running"
	s.records = append([]LedgerRecord{rec}, s.records...)
	if len(s.records) > 200 {
		s.records = s.records[:200]
	}
	s.saveLedgerLocked()
}

func (s *LedgerStore) RecordStopped(instID, endedAt string, durSec int64, endBal *float64, estCost float64, actualCost *float64, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.records {
		if s.records[i].InstanceID == instID && s.records[i].Status == "running" {
			s.records[i].Status = "stopped"
			s.records[i].EndedAt = endedAt
			s.records[i].DurationSec = durSec
			s.records[i].EndBalance = endBal
			s.records[i].EstimatedCost = estCost
			s.records[i].ActualCost = actualCost
			s.records[i].Reason = reason
			s.saveLedgerLocked()
			return
		}
	}
}

func (s *LedgerStore) RecordFailed(instID, sessionName, profile, hardware, reason string) {
	s.RecordFailedWithAccount(instID, sessionName, "", "", "", profile, hardware, reason)
}

func (s *LedgerStore) RecordFailedWithAccount(instID, sessionName, accountID, accountLabel, accountEmail, profile, hardware, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	rec := LedgerRecord{
		ID:           time.Now().UTC().Format("20060102150405") + "-" + instID,
		InstanceID:   instID,
		SessionName:  sessionName,
		AccountID:    accountID,
		AccountLabel: accountLabel,
		AccountEmail: accountEmail,
		Profile:      profile,
		Hardware:     hardware,
		Status:       "failed",
		StartedAt:    now,
		EndedAt:      now,
		Reason:       reason,
	}
	s.records = append([]LedgerRecord{rec}, s.records...)
	if len(s.records) > 200 {
		s.records = s.records[:200]
	}
	s.saveLedgerLocked()
}

func (s *LedgerStore) List() ([]LedgerRecord, LedgerSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]LedgerRecord, len(s.records))
	copy(cp, s.records)

	var sum LedgerSummary
	sum.TotalSessions = len(cp)
	for _, r := range cp {
		sum.TotalDurationSec += r.DurationSec
		sum.TotalEstimatedCU += r.EstimatedCost
		if r.ActualCost != nil {
			sum.TotalActualCU += *r.ActualCost
		} else {
			sum.TotalActualCU += r.EstimatedCost
		}
	}
	sum.TotalActualCU = math.Round(sum.TotalActualCU*1000) / 1000
	sum.TotalEstimatedCU = math.Round(sum.TotalEstimatedCU*1000) / 1000
	return cp, sum
}

func (s *LedgerStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
	s.saveLedgerLocked()
}
