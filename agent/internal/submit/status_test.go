package submit

import "testing"

func TestQueueState(t *testing.T) {
	state := newDiskState()
	state.put(&entry{Pair: "1-1", InputSHA256: "b", SubmissionID: "s1", State: "PENDING"})
	state.put(&entry{Pair: "1-1", InputSHA256: "a", SubmissionID: "s2", State: "PENDING"})
	state.put(&entry{Pair: "1-2", InputSHA256: "c", SubmissionID: "s3", State: stateDone, Verdicts: []string{StatusHacked}})
	view := QueueState{state: state}

	if got := view.PendingSHA("1-1"); got != "a" {
		t.Fatalf("PendingSHA = %q, want deterministic a", got)
	}
	if !view.Tried("1-1", "b") || view.Tried("1-1", "missing") {
		t.Fatal("Tried does not use the exact input hash")
	}
	if !view.Hacked("1-2") || view.Hacked("1-1") || view.Hacked("missing") {
		t.Fatal("Hacked does not reflect server verdicts")
	}
}
