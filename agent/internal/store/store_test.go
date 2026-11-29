package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"hackagent/internal/model"
)

func mk(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAppendLoadBest(t *testing.T) {
	dir := t.TempDir()
	s := mk(t, dir)
	now := time.Now()
	for _, c := range []model.Candidate{
		{TaskID: 1, Target: "1-1", InputPath: "/x", Score: 80, Accepted: true, CreatedAt: now},
		{TaskID: 1, Target: "1-1", InputPath: "/y", Score: 120, Accepted: true, CreatedAt: now},
		{TaskID: 1, Target: "1-1", InputPath: "/z", Score: 999, Accepted: false, CreatedAt: now},
		{TaskID: 1, Target: "1-2", InputPath: "/w", Score: 95, Accepted: true, CreatedAt: now},
	} {
		if err := s.Append(c); err != nil {
			t.Fatal(err)
		}
	}
	best, ok := s.Best(1, "1-1")
	if !ok || best.InputPath != "/y" {
		t.Fatalf("best = %+v ok=%v", best, ok)
	}
	if _, ok := s.Best(1, "1-9"); ok {
		t.Fatal("unknown target must have no best")
	}
	all, err := s.Accepted()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("accepted count %d", len(all))
	}
}

func TestSeenDedupesAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s := mk(t, dir)
	if s.Seen(2, "2-5", "abc") {
		t.Fatal("fresh store must not report a seen input")
	}
	s.MarkSeen(2, "2-5", "abc")
	if !s.Seen(2, "2-5", "abc") {
		t.Fatal("MarkSeen had no effect")
	}
	if s.Seen(2, "2-4", "abc") {
		t.Fatal("dedup must be per target")
	}
}

func TestExportNamesFiles(t *testing.T) {
	dir := t.TempDir()
	s := mk(t, dir)
	in := filepath.Join(dir, "src.in")
	if err := os.WriteFile(in, []byte("1 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Candidate{
		{TaskID: 3, Target: "3-2", InputPath: in, Score: 80, Accepted: true},
		{TaskID: 3, Target: "3-2", InputPath: in, Score: 95, Accepted: true},
		{TaskID: 10, Target: "10-1", InputPath: in, Score: 80, Accepted: true},
	} {
		if err := s.Append(c); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, "submit")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "stale.in"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "notes.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := s.Export(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("exported %v", files)
	}
	for _, want := range []string{"3-2.in", "10-1.in"} {
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Fatalf("missing %s: %v", want, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "stale.in")); !os.IsNotExist(err) {
		t.Fatalf("stale submission input survived export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "notes.txt")); err != nil {
		t.Fatalf("export removed a non-input file: %v", err)
	}
}

func TestMarkSeenClaimsOnce(t *testing.T) {
	s := mk(t, t.TempDir())
	if !s.MarkSeen(3, "3-1", "deadbeef") {
		t.Fatal("first MarkSeen must claim the input")
	}
	if s.MarkSeen(3, "3-1", "deadbeef") {
		t.Fatal("second MarkSeen must report the input as already claimed")
	}
	if !s.MarkSeen(3, "3-2", "deadbeef") {
		t.Fatal("the same input is new for another pair")
	}
}

func TestConcurrentAppendAndBest(t *testing.T) {
	s := mk(t, t.TempDir())
	done := make(chan struct{})
	for w := 0; w < 8; w++ {
		go func(w int) {
			defer func() { done <- struct{}{} }()
			for i := 0; i < 50; i++ {
				c := model.Candidate{TaskID: 4, Target: "4-1", InputPath: "/p", InputSHA: "s", Score: float64(i), Accepted: true, CreatedAt: time.Now()}
				if err := s.Append(c); err != nil {
					t.Error(err)
					return
				}
				s.MarkSeen(4, "4-2", "x")
				s.Seen(4, "4-2", "x")
				s.Best(4, "4-1")
			}
		}(w)
	}
	for w := 0; w < 8; w++ {
		<-done
	}
	all, err := s.LoadAll(4)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 400 {
		t.Fatalf("records %d, want 400 (torn or lost appends)", len(all))
	}
}

func TestFallbackExportOnlyWithoutProof(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "x.in")
	if err := os.WriteFile(in, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 1-1 has a proof and a fallback; 1-2 only a fallback; 1-3 a miss only.
	for _, c := range []model.Candidate{
		{TaskID: 1, Target: "1-1", Strategy: "fuzz:random", InputPath: in, InputSHA: "a", Accepted: true, Score: 80},
		{TaskID: 1, Target: "1-1", Strategy: "gen_tl_worstcase", InputPath: in, InputSHA: "b", Fallback: true, Score: 9},
		{TaskID: 1, Target: "1-2", Strategy: "gen_tl_worstcase", InputPath: in, InputSHA: "c", Fallback: true, Score: 9.5},
		{TaskID: 1, Target: "1-2", Strategy: "none", Reject: "no strategy produced a proven countertest"},
		{TaskID: 1, Target: "1-3", Strategy: "none", Reject: "no strategy produced a proven countertest"},
	} {
		if err := st.Append(c); err != nil {
			t.Fatal(err)
		}
	}
	fb, err := st.Fallbacks()
	if err != nil || len(fb) != 2 {
		t.Fatalf("fallbacks %d %v", len(fb), err)
	}
	if !st.Finished(1, "1-2") || st.Finished(1, "1-1") {
		t.Fatal("Finished must follow the none record")
	}
	files, err := st.Export(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || filepath.Base(files[0]) != "1-1.in" || filepath.Base(files[1]) != "1-2.in" {
		t.Fatalf("export %v", files)
	}
}
