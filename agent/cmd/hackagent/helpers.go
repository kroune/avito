package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"hackagent/internal/fetch"
	"hackagent/internal/model"
)

func runCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func upsert(list []model.Task, t model.Task) []model.Task {
	for i := range list {
		if list[i].ID == t.ID {
			list[i] = t
			return list
		}
	}
	return append(list, t)
}

func writeManifest(dir string, tasks []model.Task) error {
	return writeJSON(filepath.Join(dir, "tasks", "manifest.json"), tasks)
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func readModes(path string) (map[int]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// multiAnswerPhrase returns the phrase of the output format that permits several
// correct outputs, or an empty string. Only the output section is scanned: the
// same words in the input format describe the data, not the answer.
func multiAnswerPhrase(statement string) string {
	seg := statement
	if i := strings.Index(seg, "Формат вывода"); i >= 0 {
		seg = seg[i:]
	}
	if i := strings.Index(seg, "## Примеры"); i >= 0 {
		seg = seg[:i]
	}
	if m := multiPhrase.FindString(seg); m != "" {
		return m
	}
	return ""
}

var multiPhrase = regexp.MustCompile(`(?i)(в любом порядке|любо[йеую][\s,.;:)]|любого|любую|любые|если (таких )?(ответов|решений|вариантов) несколько|несколько (ответов|решений)|выведите любо)`)

var _ = time.Now
var _ = fetch.Options{}
