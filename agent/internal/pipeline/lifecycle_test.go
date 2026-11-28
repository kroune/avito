package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"hackagent/internal/model"
)

func TestLifecycleCancelsOnlySolvedPair(t *testing.T) {
	lifecycle := NewLifecycle()
	ctx1, cancel1 := lifecycle.Bind(context.Background(), 1, "1-1")
	defer cancel1()
	ctx2, cancel2 := lifecycle.Bind(context.Background(), 1, "1-2")
	defer cancel2()

	lifecycle.Proof(model.Candidate{TaskID: 1, Target: "1-1", Accepted: true})
	select {
	case <-ctx1.Done():
	case <-time.After(time.Second):
		t.Fatal("worker for the solved pair was not cancelled")
	}
	if ctx2.Err() != nil {
		t.Fatal("worker for another pair was cancelled")
	}
	status := lifecycle.Status(1, "1-2")
	if !strings.Contains(status, "1-1") || !strings.Contains(status, "current target is 1-2") {
		t.Fatalf("status does not describe the solved and current targets: %q", status)
	}
}

func TestLifecycleBindAfterProofIsAlreadyCancelled(t *testing.T) {
	lifecycle := NewLifecycle()
	lifecycle.Proof(model.Candidate{TaskID: 1, Target: "1-1", Accepted: true})
	ctx, cancel := lifecycle.Bind(context.Background(), 1, "1-1")
	defer cancel()
	if ctx.Err() == nil {
		t.Fatal("binding an already solved pair must return a cancelled context")
	}
}
