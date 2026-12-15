package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// adoptionOTLPStateRetention bounds the state file: items not evaluated for this
// long are dropped, and are exported again if they reappear.
const adoptionOTLPStateRetention = 90 * 24 * time.Hour

type adoptionOTLPStateEntry struct {
	Fingerprint string    `json:"fingerprint"`
	SeenAt      time.Time `json:"seen_at"`
	// Resolved and ZeroTouch record one-time metric counts already sent for the item.
	Resolved  bool `json:"resolved,omitempty"`
	ZeroTouch bool `json:"zero_touch,omitempty"`
}

type adoptionOTLPStateFile struct {
	Version int                               `json:"version"`
	Items   map[string]adoptionOTLPStateEntry `json:"items"`
}

// adoptionOTLPState remembers the last exported state of each item, so repeated
// evaluations export a span only when an item's adoption state changes.
type adoptionOTLPState struct {
	mu    sync.Mutex
	path  string
	items map[string]adoptionOTLPStateEntry
	now   func() time.Time
}

func loadAdoptionOTLPState(path string) (*adoptionOTLPState, error) {
	state := &adoptionOTLPState{path: path, items: map[string]adoptionOTLPStateEntry{}, now: time.Now}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read adoption OTLP state: %w", err)
	}
	var file adoptionOTLPStateFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != 1 {
		// A damaged or unknown state file only costs one round of repeated spans.
		adoptionOTLPLog.Printf("Ignoring unreadable adoption OTLP state file %s", path)
		return state, nil
	}
	if file.Items != nil {
		state.items = file.Items
	}
	return state, nil
}

// adoptionFingerprint covers the fields that describe an item's adoption state.
// Counters that grow over time (comments, pending age) are excluded so they do
// not cause a new span on every evaluation.
func adoptionFingerprint(report OutcomeReport) string {
	record := report.Lifecycle
	adoption := record.Adoption
	parts := []string{
		record.Type, adoption.State, adoption.Signal, adoption.Coverage, adoption.AcceptanceKind,
		strconv.FormatBool(adoption.HumanVerified), adoption.RuleVersion,
		record.Delivery.State, record.Survival.State,
		string(report.OutcomeStatus), string(report.EvidenceStrength),
		strconv.FormatBool(report.ZeroTouchEvidenceComplete), strconv.FormatBool(report.ZeroTouch),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// changed reports whether the item's state differs from the last export, and
// marks the item as seen either way.
func (s *adoptionOTLPState) changed(itemID, fingerprint string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.items[itemID]
	if ok {
		entry.SeenAt = s.now().UTC()
		s.items[itemID] = entry
	}
	return !ok || entry.Fingerprint != fingerprint
}

// counted reports which one-time metrics were already sent for the item.
func (s *adoptionOTLPState) counted(itemID string) (resolved, zeroTouch bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.items[itemID]
	return entry.Resolved, entry.ZeroTouch
}

func (s *adoptionOTLPState) record(itemID, fingerprint string, resolved, zeroTouch bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[itemID] = adoptionOTLPStateEntry{Fingerprint: fingerprint, SeenAt: s.now().UTC(), Resolved: resolved, ZeroTouch: zeroTouch}
}

func (s *adoptionOTLPState) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().UTC().Add(-adoptionOTLPStateRetention)
	for id, entry := range s.items {
		if entry.SeenAt.Before(cutoff) {
			delete(s.items, id)
		}
	}
	data, err := json.Marshal(adoptionOTLPStateFile{Version: 1, Items: s.items})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("create adoption OTLP state directory: %w", err)
	}
	if err := writeFileAtomically(s.path, data); err != nil {
		return fmt.Errorf("write adoption OTLP state: %w", err)
	}
	return nil
}
