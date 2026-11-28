package fetch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"hackagent/internal/model"
)

// The manifest has its own JSON shape because model.Task is plain data with the
// field names the Go code uses. The documented contract is snake_case, so the
// manifest is built from these carriers and read back tolerantly, because the
// CLI in cmd/hackagent also rewrites the very same file with encoding/json.

type manifestTask struct {
	ID         int                `json:"id"`
	Title      string             `json:"title"`
	Statement  string             `json:"statement"`
	Limits     manifestLimits     `json:"limits"`
	Samples    []manifestSample   `json:"samples"`
	Correct    manifestSolution   `json:"correct"`
	Wrong      []manifestSolution `json:"wrong"`
	AnswerMode string             `json:"answer_mode"`
}

type manifestLimits struct {
	TimeMS    int `json:"time_ms"`
	TLMS      int `json:"tl_ms"`
	MemoryMB  int `json:"memory_mb"`
	MaxInputB int `json:"max_input_b"`
}

type manifestSample struct {
	Input  string `json:"input"`
	Output string `json:"output"`
}

type manifestSolution struct {
	Name   string `json:"name"`
	Lang   string `json:"lang"`
	Path   string `json:"path"`
	Source string `json:"source"`
}

func toManifest(t model.Task) manifestTask {
	m := manifestTask{
		ID:        t.ID,
		Title:     t.Title,
		Statement: t.Statement,
		Limits: manifestLimits{
			TimeMS:    t.Limits.TimeMS,
			TLMS:      t.Limits.TLMS,
			MemoryMB:  t.Limits.MemoryMB,
			MaxInputB: t.Limits.MaxInputB,
		},
		Samples:    make([]manifestSample, 0, len(t.Samples)),
		Wrong:      make([]manifestSolution, 0, len(t.Wrong)),
		Correct:    solutionToManifest(t.Correct),
		AnswerMode: string(t.AnswerMode),
	}
	for _, s := range t.Samples {
		m.Samples = append(m.Samples, manifestSample{Input: s.Input, Output: s.Output})
	}
	for _, s := range t.Wrong {
		m.Wrong = append(m.Wrong, solutionToManifest(s))
	}
	if m.AnswerMode == "" {
		m.AnswerMode = string(model.AnswerUnknown)
	}
	return m
}

func solutionToManifest(s model.Solution) manifestSolution {
	return manifestSolution{Name: s.Name, Lang: s.Lang, Path: s.Path, Source: s.Source}
}

// manifestPath is the location of the manifest inside the data directory.
func manifestPath(dataDir string) string {
	return filepath.Join(dataDir, "tasks", "manifest.json")
}

// saveManifest writes the whole manifest, atomically replacing the old file.
func (f *fetcher) saveManifest(tasks []model.Task) error {
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	list := make([]manifestTask, 0, len(tasks))
	for _, t := range tasks {
		list = append(list, toManifest(t))
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	path := manifestPath(f.dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// upsertManifest merges one problem into the existing manifest. A missing or
// unreadable manifest is not an error: the entry is simply written alone.
func (f *fetcher) upsertManifest(t model.Task) error {
	existing, err := LoadManifest(f.dataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		existing = nil
	}
	merged := make([]model.Task, 0, len(existing)+1)
	replaced := false
	for _, e := range existing {
		if e.ID == t.ID {
			merged = append(merged, t)
			replaced = true
			continue
		}
		merged = append(merged, e)
	}
	if !replaced {
		merged = append(merged, t)
	}
	return f.saveManifest(merged)
}

// LoadManifest reads data/tasks/manifest.json back into tasks.
//
// It accepts both the snake_case manifest written by this package and the plain
// encoding/json shape produced when the CLI rewrites the file, because keys are
// matched case- and underscore-insensitively.
func LoadManifest(dir string) ([]model.Task, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "data"
	}
	var lastErr error
	for _, path := range []string{
		filepath.Join(dir, "tasks", "manifest.json"),
		filepath.Join(dir, "manifest.json"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		tasks, err := decodeManifest(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return tasks, nil
	}
	return nil, fmt.Errorf("manifest: %w", lastErr)
}

func decodeManifest(raw []byte) ([]model.Task, error) {
	var generic []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, fmt.Errorf("not a JSON array of tasks: %w", err)
	}
	tasks := make([]model.Task, 0, len(generic))
	for i, m := range generic {
		t, err := taskFromMap(m)
		if err != nil {
			return nil, fmt.Errorf("task %d: %w", i, err)
		}
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks, nil
}

func taskFromMap(m map[string]json.RawMessage) (model.Task, error) {
	var t model.Task
	t.ID = int(decodeNumber(pick(m, "id")))
	t.Title = decodeString(pick(m, "title"))
	t.Statement = decodeString(pick(m, "statement"))
	if mode := decodeString(pick(m, "answer_mode")); mode != "" {
		t.AnswerMode = model.AnswerMode(mode)
	} else {
		t.AnswerMode = model.AnswerUnknown
	}

	var lim map[string]json.RawMessage
	decodeInto(pick(m, "limits"), &lim)
	t.Limits = model.Limits{
		TimeMS:    int(decodeNumber(pick(lim, "time_ms"))),
		TLMS:      int(decodeNumber(pick(lim, "tl_ms"))),
		MemoryMB:  int(decodeNumber(pick(lim, "memory_mb"))),
		MaxInputB: int(decodeNumber(pick(lim, "max_input_b"))),
	}

	var samples []map[string]json.RawMessage
	decodeInto(pick(m, "samples"), &samples)
	for _, s := range samples {
		t.Samples = append(t.Samples, model.Sample{
			Input:  decodeString(pick(s, "input")),
			Output: decodeString(pick(s, "output")),
		})
	}

	var correct map[string]json.RawMessage
	decodeInto(pick(m, "correct"), &correct)
	t.Correct = solutionFromMap(correct)

	var wrong []map[string]json.RawMessage
	decodeInto(pick(m, "wrong"), &wrong)
	for _, w := range wrong {
		t.Wrong = append(t.Wrong, solutionFromMap(w))
	}
	return t, nil
}

func solutionFromMap(m map[string]json.RawMessage) model.Solution {
	if len(m) == 0 {
		return model.Solution{}
	}
	return model.Solution{
		Name:   decodeString(pick(m, "name")),
		Lang:   decodeString(pick(m, "lang")),
		Path:   decodeString(pick(m, "path")),
		Source: decodeString(pick(m, "source")),
	}
}

// pick finds a field by name, ignoring case and underscores, which makes
// "time_ms" and "TimeMS" the same key.
func pick(m map[string]json.RawMessage, names ...string) json.RawMessage {
	for key, value := range m {
		norm := normalizeKey(key)
		for _, want := range names {
			if norm == normalizeKey(want) {
				return value
			}
		}
	}
	return nil
}

func normalizeKey(s string) string {
	s = strings.ToLower(s)
	return strings.ReplaceAll(s, "_", "")
}

func decodeInto(raw json.RawMessage, dst any) {
	if len(raw) == 0 {
		return
	}
	_ = json.Unmarshal(raw, dst)
}

func decodeString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func decodeNumber(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0
	}
	return n
}
