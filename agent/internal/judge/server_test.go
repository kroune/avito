package judge

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hackagent/internal/submit"
)

// postAPI uploads one payload the way internal/submit does: raw body,
// X-Filename, bearer token, idempotency key.
func postAPI(t *testing.T, base, name, key string, body []byte) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/submissions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer local")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", name)
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST status %d: %s", resp.StatusCode, raw)
	}
	return decodeBody(t, resp.Body)
}

func decodeBody(t *testing.T, r io.Reader) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.NewDecoder(r).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// pollAPI polls until the submission is DONE or the deadline passes.
func pollAPI(t *testing.T, base, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/submissions/"+id, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer local")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out := decodeBody(t, resp.Body)
		resp.Body.Close()
		if out["state"] == "DONE" {
			return out
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("submission never became DONE")
	return nil
}

func TestAPISubmissionProtocol(t *testing.T) {
	srv := &Server{Judge: newJudge(t)}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// A single hacking input: WA on 1-1.
	first := postAPI(t, ts.URL, "1-1.in", "key-1", []byte("7 2\n"))
	id, _ := first["submission_id"].(string)
	if id == "" || first["state"] == "" {
		t.Fatalf("bad POST response: %v", first)
	}
	done := pollAPI(t, ts.URL, id)
	results, _ := done["results"].(map[string]any)
	if got := statusOf(t, results, "1-1"); got != "HACKED" {
		t.Fatalf("1-1 = %q, want HACKED (%v)", got, done)
	}

	// The same idempotency key must return the same submission, not re-judge.
	again := postAPI(t, ts.URL, "1-1.in", "key-1", []byte("7 2\n"))
	if again["submission_id"] != id {
		t.Fatalf("idempotent retry got %v, want id %s", again["submission_id"], id)
	}

	// A surviving input and a malformed one through the same path.
	second := postAPI(t, ts.URL, "1-1.in", "key-2", []byte("1 2\n"))
	done = pollAPI(t, ts.URL, second["submission_id"].(string))
	if got := statusOf(t, done["results"].(map[string]any), "1-1"); got != "NOT_HACKED" {
		t.Fatalf("surviving input = %q, want NOT_HACKED", got)
	}
	third := postAPI(t, ts.URL, "1-1.in", "key-3", []byte("+1 2\n"))
	done = pollAPI(t, ts.URL, third["submission_id"].(string))
	if got := statusOf(t, done["results"].(map[string]any), "1-1"); got != "INVALID_TEST" {
		t.Fatalf("malformed input = %q, want INVALID_TEST", got)
	}

	// Progress collapses the pair's history to HACKED, and a fresh submit
	// service learns it as an external proof.
	resp, err := http.Get(ts.URL + "/api/v1/progress")
	if err != nil {
		t.Fatal(err)
	}
	var progress struct {
		Results map[string]any `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&progress); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if progress.Results["1-1"] != "HACKED" {
		t.Fatalf("progress 1-1 = %v, want HACKED", progress.Results["1-1"])
	}
	dir := t.TempDir()
	service, err := submit.New(submit.Config{Server: ts.URL, Token: "t", AllowHTTP: true,
		InputDir: filepath.Join(dir, "in"), StateDir: filepath.Join(dir, "state")})
	if err != nil {
		t.Fatal(err)
	}
	learned, err := service.SyncProgress(context.Background())
	if err != nil || len(learned) != 1 || learned[0] != "1-1" {
		t.Fatalf("SyncProgress = %v, %v", learned, err)
	}
	view, err := submit.NewTracker(filepath.Join(dir, "state")).View()
	if err != nil || !view.Hacked("1-1") {
		t.Fatalf("external hack not visible: %v %v", view.Hacked("1-1"), err)
	}
	if learned, _ := service.SyncProgress(context.Background()); len(learned) != 0 {
		t.Fatalf("second sync learned %v again", learned)
	}

	// Without a bearer token the API refuses.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions", bytes.NewReader([]byte("7 2\n")))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST got %d, want 401", resp.StatusCode)
	}
}

func statusOf(t *testing.T, results map[string]any, pair string) string {
	t.Helper()
	v, ok := results[pair]
	if !ok {
		t.Fatalf("no result for %s in %v", pair, results)
	}
	switch tv := v.(type) {
	case string:
		return tv
	case []any:
		if len(tv) == 0 {
			t.Fatalf("empty result array for %s", pair)
		}
		s, _ := tv[0].(string)
		return s
	}
	t.Fatalf("unexpected result shape for %s: %T", pair, v)
	return ""
}

// TestAPIZipSubmission drives a two-pair ZIP, the shape the submit client
// uploads when more than one input is new.
func TestAPIZipSubmission(t *testing.T) {
	srv := &Server{Judge: newJudge(t)}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	dir := t.TempDir()
	zipPath := filepath.Join(dir, "countertests.zip")
	writeZip(t, zipPath, map[string]string{"1-1.in": "7 2\n", "1-2.in": "200 1\n"})
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	posted := postAPI(t, ts.URL, "countertests.zip", "zip-1", raw)
	done := pollAPI(t, ts.URL, posted["submission_id"].(string))
	results := done["results"].(map[string]any)
	if got := statusOf(t, results, "1-1"); got != "HACKED" {
		t.Fatalf("1-1 = %q, want HACKED", got)
	}
	if got := statusOf(t, results, "1-2"); got != "HACKED" {
		t.Fatalf("1-2 = %q, want HACKED (assertion RE)", got)
	}
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
