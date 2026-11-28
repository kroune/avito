package submit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const stateVersion = 1

// diskState is indexed by pair first and input digest second. In particular,
// a verdict for one input must not make a different input for the pair tried.
type diskState struct {
	Version int                          `json:"version"`
	Entries map[string]map[string]*entry `json:"entries"`
}

type entry struct {
	Pair           string   `json:"pair"`
	InputSHA256    string   `json:"input_sha256"`
	Filename       string   `json:"filename"`
	SubmissionID   string   `json:"submission_id"`
	State          string   `json:"state"`
	IdempotencyKey string   `json:"idempotency_key"`
	NextPollUnixMS int64    `json:"next_poll_at_unix_ms,omitempty"`
	Verdicts       []string `json:"verdicts,omitempty"`
}

func newDiskState() *diskState {
	return &diskState{Version: stateVersion, Entries: map[string]map[string]*entry{}}
}

func loadState(path string) (*diskState, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return newDiskState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var state diskState
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&state); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	if state.Version != stateVersion {
		return nil, fmt.Errorf("decode state: unsupported version %d", state.Version)
	}
	if state.Entries == nil {
		state.Entries = map[string]map[string]*entry{}
	}
	for pair, byHash := range state.Entries {
		for hash, e := range byHash {
			if e == nil {
				return nil, fmt.Errorf("decode state: null entry for %s/%s", pair, hash)
			}
			if e.Pair != pair || e.InputSHA256 != hash || e.SubmissionID == "" {
				return nil, fmt.Errorf("decode state: invalid entry for %s/%s", pair, hash)
			}
		}
	}
	return &state, nil
}

// saveState writes and syncs a temporary file before renaming it. A crash can
// therefore expose the old state or the new state, never a partial JSON file.
func saveState(path string, state *diskState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	raw = append(raw, '\n')

	f, err := os.CreateTemp(filepath.Dir(path), ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary state: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("protect temporary state: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return fmt.Errorf("write temporary state: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync temporary state: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temporary state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace state: %w", err)
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		err = dir.Sync()
		closeErr := dir.Close()
		if err != nil {
			return fmt.Errorf("sync state directory: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("close state directory: %w", closeErr)
		}
	}
	return nil
}

func (s *diskState) put(e *entry) {
	byHash := s.Entries[e.Pair]
	if byHash == nil {
		byHash = map[string]*entry{}
		s.Entries[e.Pair] = byHash
	}
	byHash[e.InputSHA256] = e
}

func (s *diskState) hacked(pair string) bool {
	for _, e := range s.Entries[pair] {
		for _, verdict := range e.Verdicts {
			if verdict == StatusHacked {
				return true
			}
		}
	}
	return false
}

func (s *diskState) pending() int {
	ids := map[string]bool{}
	for _, byHash := range s.Entries {
		for _, e := range byHash {
			if e.State != stateDone {
				ids[e.SubmissionID] = true
			}
		}
	}
	return len(ids)
}
