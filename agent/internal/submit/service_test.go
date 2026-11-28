package submit

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "test-token-that-must-not-be-persisted"

func TestSingleRawAndHackedSuppression(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	writeInput(t, inputDir, "1-1.in", []byte("first input\n"))
	raw := []byte("first input\n")
	var posts, gets atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			posts.Add(1)
			checkUploadHeaders(t, r, "1-1.in")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upload: %v", err)
			}
			if !bytes.Equal(body, raw) {
				t.Errorf("raw upload = %q, want %q", body, raw)
			}
			writeResponse(t, w, `{"submission_id":"sub-raw","state":"DONE","poll_after_ms":0,"results":{"1-1":"HACKED"}}`)
		case http.MethodGet:
			gets.Add(1)
			writeResponse(t, w, `{}`)
		}
	}))
	defer server.Close()

	service := newTestService(t, server.URL, inputDir, stateDir)
	report, err := service.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report.Submitted, []string{"1-1.in"}) || report.Pending != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.Verdicts) != 1 || !reflect.DeepEqual(report.Verdicts[0].Statuses, []string{StatusHacked}) {
		t.Fatalf("unexpected verdicts: %+v", report.Verdicts)
	}

	// A different input for an already hacked pair must not be submitted.
	writeInput(t, inputDir, "1-1.in", []byte("different input\n"))
	report, err = newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Submitted) != 0 || posts.Load() != 1 || gets.Load() != 0 {
		t.Fatalf("HACKED did not suppress the pair: report=%+v posts=%d gets=%d", report, posts.Load(), gets.Load())
	}
	assertTokenAbsentFromState(t, stateDir)
}

func TestDeterministicZIPAndRetry(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	writeInput(t, inputDir, "1-2.in", []byte("second\n"))
	writeInput(t, inputDir, "1-1.in", []byte("first\n"))

	var mu sync.Mutex
	var keys []string
	var payloads [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %s", r.Method)
			writeResponse(t, w, `{}`)
			return
		}
		checkUploadHeaders(t, r, zipFilename)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upload: %v", err)
		}
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		payloads = append(payloads, append([]byte(nil), body...))
		attempt := len(keys)
		mu.Unlock()
		if attempt == 1 {
			// Deliberately include the token to verify that HTTP errors do not
			// copy an upstream response into logs.
			http.Error(w, testToken, http.StatusInternalServerError)
			return
		}
		writeResponse(t, w, `{"submission_id":"sub-zip","state":"DONE","poll_after_ms":0,"results":{"1-1":["NOT_HACKED"],"1-2":"INVALID_TEST"}}`)
	}))
	defer server.Close()

	if _, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background()); err == nil {
		t.Fatal("first upload unexpectedly succeeded")
	} else if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaked token: %v", err)
	}
	report, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Verdicts) != 2 || report.Pending != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}

	mu.Lock()
	if len(keys) != 2 || keys[0] != keys[1] {
		t.Fatalf("idempotency keys changed across retry: %q", keys)
	}
	if len(keys[0]) != 36 || strings.Count(keys[0], "-") != 4 {
		t.Fatalf("idempotency key is not a UUID: %q", keys[0])
	}
	if len(payloads) != 2 || !bytes.Equal(payloads[0], payloads[1]) {
		t.Fatalf("ZIP payload changed across retry")
	}
	archive, err := zip.NewReader(bytes.NewReader(payloads[1]), int64(len(payloads[1])))
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(archive.File) != 2 || archive.File[0].Name != "1-1.in" || archive.File[1].Name != "1-2.in" {
		t.Fatalf("ZIP entries are not in natural deterministic order: %+v", archive.File)
	}
	for i, want := range []string{"first\n", "second\n"} {
		if !archive.File[i].Modified.Equal(zipTimestamp) {
			t.Errorf("ZIP entry %s timestamp = %s", archive.File[i].Name, archive.File[i].Modified)
		}
		file, err := archive.File[i].Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(file)
		file.Close()
		if err != nil || string(content) != want {
			t.Errorf("ZIP entry %s = %q, %v; want %q", archive.File[i].Name, content, err, want)
		}
	}

	// Both exact hashes are final, so another cycle performs no request.
	if _, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 {
		t.Fatalf("duplicate upload after final state: %d requests", len(keys))
	}
	assertTokenAbsentFromState(t, stateDir)
}

func TestPollingResumeAndContentHashKeying(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	writeInput(t, inputDir, "2-5.in", []byte("input A\n"))

	var mu sync.Mutex
	var posts []string
	var gets []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Errorf("Authorization = %q", got)
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			posts = append(posts, r.Header.Get("Idempotency-Key"))
			id := fmt.Sprintf("sub-%d", len(posts))
			if len(posts) < 3 {
				writeResponse(t, w, fmt.Sprintf(`{"submission_id":%q,"state":"PENDING","poll_after_ms":0}`, id))
				return
			}
			writeResponse(t, w, `{"submission_id":"sub-3","state":"DONE","poll_after_ms":0,"results":{"2-5":"HACKED"}}`)
		case http.MethodGet:
			id := filepath.Base(r.URL.Path)
			gets = append(gets, id)
			switch len(gets) {
			case 1:
				if id != "sub-1" {
					t.Errorf("first poll = %s", id)
				}
				writeResponse(t, w, `{"submission_id":"sub-1","state":"DONE","poll_after_ms":0,"results":{"2-5":["NOT_HACKED"]}}`)
			case 2:
				if id != "sub-2" {
					t.Errorf("second poll = %s", id)
				}
				writeResponse(t, w, `{"submission_id":"sub-2","state":"DONE","poll_after_ms":0,"results":{"2-5":"INVALID_TEST"}}`)
			default:
				t.Errorf("unexpected extra poll for %s", id)
				writeResponse(t, w, `{}`)
			}
		}
	}))
	defer server.Close()

	// A accepts the upload but remains pending.
	report, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background())
	if err != nil || report.Pending != 1 {
		t.Fatalf("first cycle: report=%+v err=%v", report, err)
	}
	// A fresh service resumes from disk and polls instead of uploading A again.
	report, err = newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Verdicts) != 1 || !reflect.DeepEqual(report.Verdicts[0].Statuses, []string{StatusNotHacked}) {
		t.Fatalf("unexpected NOT_HACKED result: %+v", report)
	}
	// A is known NOT_HACKED and must not be retried.
	if _, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	// B has the same pair and filename but a different hash, so it is new.
	writeInput(t, inputDir, "2-5.in", []byte("input B\n"))
	if _, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	// C is also new. This cycle first learns B is INVALID_TEST, then submits C;
	// C's immediate HACKED verdict suppresses every later input for the pair.
	writeInput(t, inputDir, "2-5.in", []byte("input C\n"))
	report, err = newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report.Polled, []string{"sub-2"}) || !reflect.DeepEqual(report.Submitted, []string{"2-5.in"}) {
		t.Fatalf("poll/submit cycle report: %+v", report)
	}
	writeInput(t, inputDir, "2-5.in", []byte("input D\n"))
	if _, err := newTestService(t, server.URL, inputDir, stateDir).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 3 || len(gets) != 2 {
		t.Fatalf("requests: %d posts, %d gets; want 3 and 2", len(posts), len(gets))
	}
	assertTokenAbsentFromState(t, stateDir)
}

func TestPollAfterDelay(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	writeInput(t, inputDir, "3-2.in", []byte("input\n"))
	now := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	var gets atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writeResponse(t, w, `{"submission_id":"sub-delay","state":"PENDING","poll_after_ms":30000}`)
		case http.MethodGet:
			gets.Add(1)
			writeResponse(t, w, `{"submission_id":"sub-delay","state":"DONE","poll_after_ms":0,"results":{"3-2":["INVALID_TEST","INVALID_TEST"]}}`)
		}
	}))
	defer server.Close()

	config := testConfig(server.URL, inputDir, stateDir)
	config.Now = func() time.Time { return now }
	service, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, elapsed := range []time.Duration{0, 29 * time.Second} {
		now = time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC).Add(elapsed)
		if _, err := service.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gets.Load() != 0 {
		t.Fatalf("polled before poll_after_ms: %d", gets.Load())
	}
	now = now.Add(time.Second)
	report, err := service.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gets.Load() != 1 || len(report.Verdicts) != 1 || !reflect.DeepEqual(report.Verdicts[0].Statuses, []string{StatusInvalidTest, StatusInvalidTest}) {
		t.Fatalf("delayed poll: gets=%d report=%+v", gets.Load(), report)
	}
}

func TestConcurrentServicesDoNotDuplicate(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	writeInput(t, inputDir, "4-1.in", []byte("input\n"))
	var posts atomic.Int32
	postStarted := make(chan struct{})
	releasePost := make(chan struct{})
	var once sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			if posts.Add(1) == 1 {
				once.Do(func() { close(postStarted) })
				<-releasePost
			}
			writeResponse(t, w, `{"submission_id":"sub-shared","state":"PENDING","poll_after_ms":100000}`)
		case http.MethodGet:
			writeResponse(t, w, `{"submission_id":"sub-shared","state":"PENDING","poll_after_ms":100000}`)
		}
	}))
	defer server.Close()

	first := newTestService(t, server.URL, inputDir, stateDir)
	second := newTestService(t, server.URL, inputDir, stateDir)
	errs := make(chan error, 2)
	go func() {
		_, err := first.Tick(context.Background())
		errs <- err
	}()
	<-postStarted
	go func() {
		_, err := second.Tick(context.Background())
		errs <- err
	}()
	close(releasePost)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if posts.Load() != 1 {
		t.Fatalf("two locked watch processes made %d posts", posts.Load())
	}
}

func TestHTTPSRequiredAndOversizeRejected(t *testing.T) {
	root := t.TempDir()
	_, err := New(Config{
		Server: "http://contest.example", Token: testToken,
		InputDir: filepath.Join(root, "in"), StateDir: filepath.Join(root, "state"),
	})
	if err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("plaintext production URL accepted: %v", err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeResponse(t, w, `{}`)
	}))
	defer server.Close()
	inputDir := filepath.Join(root, "input")
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeInput(t, inputDir, "5-1.in", make([]byte, MaxUpload+1))
	service := newTestService(t, server.URL, inputDir, filepath.Join(root, "state2"))
	if _, err := service.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "15 MiB") {
		t.Fatalf("oversize input error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("oversize input caused %d requests", requests.Load())
	}
}

func testConfig(server, inputDir, stateDir string) Config {
	return Config{
		Server: server, Token: testToken, InputDir: inputDir, StateDir: stateDir,
		AllowHTTP: true,
	}
}

func newTestService(t *testing.T, server, inputDir, stateDir string) *Service {
	t.Helper()
	service, err := New(testConfig(server, inputDir, stateDir))
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func writeInput(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkUploadHeaders(t *testing.T, r *http.Request, filename string) {
	t.Helper()
	if r.URL.Path != "/api/v1/submissions" {
		t.Errorf("path = %q", r.URL.Path)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		t.Errorf("Authorization = %q", got)
	}
	if got := r.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := r.Header.Get("X-Filename"); got != filename {
		t.Errorf("X-Filename = %q, want %q", got, filename)
	}
	if r.Header.Get("Idempotency-Key") == "" {
		t.Error("missing Idempotency-Key")
	}
}

func writeResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func assertTokenAbsentFromState(t *testing.T, stateDir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(testToken)) {
		t.Fatalf("state contains token: %s", raw)
	}
	var state diskState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("state is not complete JSON after atomic writes: %v", err)
	}
}
