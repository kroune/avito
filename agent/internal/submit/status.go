package submit

import (
	"path/filepath"
	"sort"
)

// QueueState is a read-only snapshot of the persistent server verdicts.
// Run and submit processes can share it through the same state directory.
type QueueState struct {
	state *diskState
}

// Tracker loads server-side submission state. Successful reads see complete
// snapshots because Service replaces state.json atomically.
type Tracker struct {
	stateDir string
}

func NewTracker(stateDir string) *Tracker {
	return &Tracker{stateDir: stateDir}
}

func (t *Tracker) View() (QueueState, error) {
	state, err := loadState(filepath.Join(t.stateDir, "state.json"))
	if err != nil {
		return QueueState{}, err
	}
	return QueueState{state: state}, nil
}

// Hacked reports whether the server has accepted any input for this pair.
func (q QueueState) Hacked(pair string) bool {
	return q.state != nil && q.state.hacked(pair)
}

// Tried reports whether this exact input has already been accepted for upload.
func (q QueueState) Tried(pair, inputSHA256 string) bool {
	if q.state == nil {
		return false
	}
	_, ok := q.state.Entries[pair][inputSHA256]
	return ok
}

// PendingSHA returns one input awaiting a final server verdict. The exporter
// keeps that input in place until the verdict arrives, ensuring one PENDING
// candidate per pair. Multiple entries can only come from an older/external
// producer; lexical order keeps the choice deterministic.
func (q QueueState) PendingSHA(pair string) string {
	if q.state == nil {
		return ""
	}
	byHash := q.state.Entries[pair]
	hashes := make([]string, 0, len(byHash))
	for hash, e := range byHash {
		if e.State != stateDone {
			hashes = append(hashes, hash)
		}
	}
	if len(hashes) == 0 {
		return ""
	}
	sort.Strings(hashes)
	return hashes[0]
}
