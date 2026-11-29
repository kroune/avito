// Package store keeps every accepted and rejected candidate as an append-only
// record, and exports the final submission files.
//
// The record is the deliverable: with a single attempt per pair on the final
// stage, the choice at the end is made from these records alone, long after the
// agent session that produced them is gone.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"hackagent/internal/model"
)

// Store writes JSONL records under one directory. It is safe for concurrent
// use: workers attack pairs in parallel and cross-gating lets any worker append
// a proof for any pair of the same task.
type Store struct {
	Dir string

	mu   sync.RWMutex // guards seen and the record files
	seen map[string]bool
}

// Open prepares the directory and indexes already known inputs.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{Dir: dir, seen: map[string]bool{}}
	all, err := s.Accepted()
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		s.seen[key(c.TaskID, c.Target, c.InputSHA)] = true
	}
	return s, nil
}

// Seen reports whether this exact input was already evaluated for the pair.
func (s *Store) Seen(taskID int, target, sha string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.seen[key(taskID, target, sha)]
}

// MarkSeen records an input hash without adding a candidate record. It
// reports whether the hash was new, so a caller can claim an input for a pair
// atomically.
func (s *Store) MarkSeen(taskID int, target, sha string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(taskID, target, sha)
	if s.seen[k] {
		return false
	}
	s.seen[k] = true
	return true
}

// Append writes one candidate.
func (s *Store) Append(c model.Candidate) error {
	s.mu.Lock()
	path := filepath.Join(s.Dir, fmt.Sprintf("%d.jsonl", c.TaskID))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	raw, err := json.Marshal(c)
	if err == nil {
		_, err = f.Write(append(raw, '\n'))
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		s.seen[key(c.TaskID, c.Target, c.InputSHA)] = true
	}
	s.mu.Unlock()
	return err
}

// LoadAll returns every record of one task.
func (s *Store) LoadAll(taskID int) ([]model.Candidate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadAllLocked(taskID)
}

func (s *Store) loadAllLocked(taskID int) ([]model.Candidate, error) {
	path := filepath.Join(s.Dir, fmt.Sprintf("%d.jsonl", taskID))
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []model.Candidate
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var c model.Candidate
		if err := json.Unmarshal(line, &c); err != nil {
			continue
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

// Accepted returns every accepted candidate across all tasks.
func (s *Store) Accepted() ([]model.Candidate, error) {
	return s.collect(func(c model.Candidate) bool { return c.Accepted })
}

// Fallbacks returns every near-miss candidate across all tasks: valid inputs
// that are not proofs but are worth submitting when the pair has nothing else.
func (s *Store) Fallbacks() ([]model.Candidate, error) {
	return s.collect(func(c model.Candidate) bool { return !c.Accepted && c.Fallback })
}

// Finished reports whether the pair's model attack ended without a proof: the
// pipeline writes one Strategy "none" record when it gives up.
func (s *Store) Finished(taskID int, target string) bool {
	cs, err := s.LoadAll(taskID)
	if err != nil {
		return false
	}
	for _, c := range cs {
		if c.Target == target && c.Strategy == "none" && !c.Accepted {
			return true
		}
	}
	return false
}

func (s *Store) collect(keep func(model.Candidate) bool) ([]model.Candidate, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	var out []model.Candidate
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		var id int
		if _, err := fmt.Sscanf(e.Name(), "%d.jsonl", &id); err != nil {
			continue
		}
		cs, err := s.LoadAll(id)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if keep(c) {
				out = append(out, c)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskID != out[j].TaskID {
			return out[i].TaskID < out[j].TaskID
		}
		return out[i].Score > out[j].Score
	})
	return out, nil
}

// Best returns the highest scoring accepted candidate for one pair.
func (s *Store) Best(taskID int, target string) (model.Candidate, bool) {
	cs, err := s.LoadAll(taskID)
	if err != nil {
		return model.Candidate{}, false
	}
	var best model.Candidate
	found := false
	for _, c := range cs {
		if !c.Accepted || c.Target != target {
			continue
		}
		if !found || c.Score > best.Score {
			best, found = c, true
		}
	}
	return best, found
}

// Export writes the selection as contest submission files, named
// "<task>-<solution>.in", into dir.
func (s *Store) Export(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".in" {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	all, err := s.Accepted()
	if err != nil {
		return nil, err
	}
	best := map[string]model.Candidate{}
	for _, c := range all {
		k := model.SubmissionPair(c.TaskID, c.Target)
		if cur, ok := best[k]; !ok || c.Score > cur.Score {
			best[k] = c
		}
	}
	// A pair with no proof still gets its best near miss: on the final one
	// file per pair is submitted and a near miss beats an empty slot.
	fallbacks, err := s.Fallbacks()
	if err != nil {
		return nil, err
	}
	for _, c := range fallbacks {
		k := model.SubmissionPair(c.TaskID, c.Target)
		if cur, ok := best[k]; ok && (cur.Accepted || cur.Score >= c.Score) {
			continue
		}
		best[k] = c
	}
	var written []string
	for name, c := range best {
		raw, err := os.ReadFile(c.InputPath)
		if err != nil {
			return written, err
		}
		path := filepath.Join(dir, name+".in")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			return written, err
		}
		written = append(written, path)
	}
	sort.Strings(written)
	return written, nil
}

// KeepInput copies a candidate's input file under <Dir>/inputs and points
// the candidate at the copy. Scratch files are overwritten by the next
// attempt, so every proof that reaches the store owns a stable copy. On any
// failure the candidate is returned unchanged.
func (s *Store) KeepInput(taskID int, target string, c model.Candidate) model.Candidate {
	persist := filepath.Join(s.Dir, "inputs")
	if err := os.MkdirAll(persist, 0o755); err != nil {
		return c
	}
	short := trimPrefix(target, fmt.Sprintf("%d-", taskID))
	dst := filepath.Join(persist, fmt.Sprintf("%d-%s-%s.in", taskID, short, c.InputSHA))
	raw, err := os.ReadFile(c.InputPath)
	if err != nil {
		return c
	}
	if err := os.WriteFile(dst, raw, 0o644); err == nil {
		c.InputPath = dst
	}
	return c
}

func key(taskID int, target, sha string) string {
	return fmt.Sprintf("%d|%s|%s", taskID, target, sha)
}

func trimPrefix(s, prefix string) string {
	if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):]
	}
	return s
}

// Rewrite replaces the records of one task with those returned by fn, which
// receives every record in file order and may change or drop them. The file is
// written atomically, so a crash leaves either the old or the new content.
func (s *Store) Rewrite(taskID int, fn func(c model.Candidate) (model.Candidate, bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.loadAllLocked(taskID)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, c := range all {
		nc, keep := fn(c)
		if !keep {
			continue
		}
		raw, err := json.Marshal(nc)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	path := filepath.Join(s.Dir, fmt.Sprintf("%d.jsonl", taskID))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// BestFallback returns the highest scoring near-miss for one pair.
func (s *Store) BestFallback(taskID int, target string) (model.Candidate, bool) {
	cs, err := s.LoadAll(taskID)
	if err != nil {
		return model.Candidate{}, false
	}
	var best model.Candidate
	found := false
	for _, c := range cs {
		if c.Accepted || !c.Fallback || c.Target != target {
			continue
		}
		if !found || c.Score > best.Score {
			best, found = c, true
		}
	}
	return best, found
}

// KeepFallback appends a near-miss only when it beats the pair's best one so
// far; a fuzzer that lands near the threshold on every seed would otherwise
// write hundreds of records that all lose to the first good one.
func (s *Store) KeepFallback(c model.Candidate) (bool, error) {
	if cur, ok := s.BestFallback(c.TaskID, c.Target); ok && cur.Score >= c.Score {
		return false, nil
	}
	return true, s.Append(c)
}
