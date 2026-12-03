package llm

import (
	"cmp"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Which free models have been answering on this machine lately (free-health.ts).
//
// The free router's static order was right on the day it was measured; a week later one of those
// models is overloaded or gated and every turn spends its first attempt finding that out again.
// So each candidate's recent successes and failures are kept in free-health.json beside the usage
// meter (the TypeScript engine's file), and the router tries the ones that have been working
// first. Counts decay to nothing over a week, so an old outage is forgotten and no model is
// excluded for good. Nothing here may fail a model call: an unreadable file is no ranking.

const (
	freeHealthWindow = 7 * 24 * time.Hour
	// freeHealthModels bounds the file: it cannot grow with every model OpenRouter ever listed.
	freeHealthModels = 64
)

// freeModelHealth is one model's record. UpdatedAt is in milliseconds since the epoch.
type freeModelHealth struct {
	Successes   float64 `json:"successes"`
	Failures    float64 `json:"failures"`
	UpdatedAt   float64 `json:"updatedAt"`
	LastFailure string  `json:"lastFailure,omitempty"`
}

// FreeHealthFile is where the health records are kept.
func FreeHealthFile(configDir string) string { return filepath.Join(configDir, "free-health.json") }

// parseFreeHealth keeps only well-formed records.
func parseFreeHealth(data []byte) map[string]freeModelHealth {
	var file struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	out := map[string]freeModelHealth{}
	if json.Unmarshal(data, &file) != nil {
		return out
	}
	for id, raw := range file.Models {
		var row struct {
			Successes, Failures, UpdatedAt *float64
			LastFailure                    string
		}
		if len(id) > 256 || json.Unmarshal(raw, &row) != nil || row.Successes == nil || row.Failures == nil || row.UpdatedAt == nil ||
			*row.Successes < 0 || *row.Failures < 0 || *row.UpdatedAt < 0 {
			continue
		}
		out[id] = freeModelHealth{Successes: *row.Successes, Failures: *row.Failures, UpdatedAt: *row.UpdatedAt,
			LastFailure: clip(controlChars.ReplaceAllString(row.LastFailure, " "), 120)}
	}
	return out
}

// healthWeight is how much of a record's counts still count: 1 when fresh, 0 after the window.
func healthWeight(record freeModelHealth, now time.Time) float64 {
	age := max(0, float64(now.UnixMilli())-record.UpdatedAt)
	return max(0, 1-age/float64(freeHealthWindow.Milliseconds()))
}

// healthScore is a success rate with a neutral prior: 0.5 with no recent history, never 0 or 1.
func healthScore(record freeModelHealth, known bool, now time.Time) float64 {
	if !known {
		return 0.5
	}
	weight := healthWeight(record, now)
	return (record.Successes*weight + 1) / ((record.Successes+record.Failures)*weight + 2)
}

// recordFreeOutcome adds one outcome to a model's record, decaying what was there first, and
// drops the records that have expired. failure is "" for a success.
func recordFreeOutcome(records map[string]freeModelHealth, id, failure string, now time.Time) map[string]freeModelHealth {
	kept := map[string]freeModelHealth{}
	for key, record := range records {
		if healthWeight(record, now) > 0 {
			kept[key] = record
		}
	}
	previous := kept[id]
	weight := healthWeight(previous, now)
	next := freeModelHealth{Successes: previous.Successes * weight, Failures: previous.Failures * weight,
		UpdatedAt: float64(now.UnixMilli()), LastFailure: previous.LastFailure}
	if failure == "" {
		next.Successes++
	} else {
		next.Failures++
		next.LastFailure = clip(failure, 120)
	}
	next.Successes, next.Failures = math.Round(next.Successes*1000)/1000, math.Round(next.Failures*1000)/1000
	kept[id] = next
	if len(kept) > freeHealthModels {
		ids := make([]string, 0, len(kept))
		for key := range kept {
			ids = append(ids, key)
		}
		slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(kept[b].UpdatedAt, kept[a].UpdatedAt) })
		for _, key := range ids[freeHealthModels:] {
			delete(kept, key)
		}
	}
	return kept
}

// orderByFreeHealth is models reordered by recent health, best first. The measured fit is a tier
// above health: a chat-sized or very slow model answers without error all day, a success rate
// that says nothing about whether it can do the work. Ties keep their incoming order, so with no
// history this is the identity, and nothing is ever removed.
func orderByFreeHealth(models []FreeModel, records map[string]freeModelHealth, now time.Time) []FreeModel {
	out := slices.Clone(models)
	score := func(m FreeModel) float64 {
		record, known := records[m.ID]
		return healthScore(record, known, now)
	}
	slices.SortStableFunc(out, func(a, b FreeModel) int {
		if ta, tb := freeTierOrLast(a.ID), freeTierOrLast(b.ID); ta != tb {
			return ta - tb
		}
		switch sa, sb := score(a), score(b); {
		case sa > sb:
			return -1
		case sa < sb:
			return 1
		}
		return 0
	})
	return out
}

// freeHealth reads and records outcomes, in turn within the process.
type freeHealth struct {
	file string
	now  func() time.Time
	mu   sync.Mutex
}

func (h *freeHealth) records() map[string]freeModelHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, _ := os.ReadFile(h.file)
	return parseFreeHealth(data)
}

func (h *freeHealth) record(id, failure string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, _ := os.ReadFile(h.file)
	_ = writeStateFile(h.file, map[string]any{"version": 1, "models": recordFreeOutcome(parseFreeHealth(data), id, failure, h.now())})
}
