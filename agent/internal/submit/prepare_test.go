package submit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPrepareRunsAfterPollingAndCanReplaceDeclinedInput(t *testing.T) {
	inputDir := t.TempDir()
	stateDir := t.TempDir()
	oldInput := []byte("old\n")
	newInput := []byte("new\n")
	writeInput(t, inputDir, "1-1.in", oldInput)
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			posts.Add(1)
			writeResponse(t, w, `{"submission_id":"sub-1","state":"PENDING","poll_after_ms":0}`)
		case http.MethodGet:
			writeResponse(t, w, `{"submission_id":"sub-1","state":"DONE","results":{"1-1":["NOT_HACKED"]}}`)
		}
	}))
	defer server.Close()

	service := newTestService(t, server.URL, inputDir, stateDir)
	if _, err := service.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	called := false
	_, err := service.Tick(context.Background(), func(view QueueState) error {
		called = true
		sum := sha256.Sum256(oldInput)
		hash := hex.EncodeToString(sum[:])
		if !view.Tried("1-1", hash) {
			t.Fatal("prepare ran before the old input was recorded")
		}
		if pending := view.PendingSHA("1-1"); pending != "" {
			t.Fatalf("prepare ran before polling completed: still pending %s", pending)
		}
		writeInput(t, inputDir, "1-1.in", newInput)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("prepare callback was not called")
	}
	if posts.Load() != 2 {
		t.Fatalf("declined input was not replaced in the same cycle: %d POSTs", posts.Load())
	}
}
