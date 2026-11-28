package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hackagent/internal/model"
)

func setup(t *testing.T, name, body string) (model.Solution, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "in.txt")
	if err := os.WriteFile(input, []byte("2 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lang := "py"
	if strings.HasSuffix(name, ".cpp") {
		lang = "cpp"
	}
	return model.Solution{Name: "s", Lang: lang, Path: p, Source: body}, input
}

func newRunner(t *testing.T) *Local {
	t.Helper()
	dir := t.TempDir()
	l := NewLocal(filepath.Join(dir, "bin"), dir)
	l.CPUPaddingMS = 500
	return l
}

func TestPythonOK(t *testing.T) {
	sol, input := setup(t, "s.py", "a,b=map(int,input().split())\nprint(a+b)\n")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictOK {
		t.Fatalf("verdict %s stderr %s", res.Verdict, res.Stderr)
	}
	if strings.TrimSpace(res.Stdout) != "5" {
		t.Fatalf("stdout %q", res.Stdout)
	}
	if res.CPUms <= 0 {
		t.Fatalf("cpu time was not measured: %d", res.CPUms)
	}
}

func TestPythonRuntimeError(t *testing.T) {
	sol, input := setup(t, "s.py", "raise SystemExit(3)\n")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictRE {
		t.Fatalf("verdict %s want RE", res.Verdict)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code %d", res.ExitCode)
	}
}

func TestPythonTimeout(t *testing.T) {
	sol, input := setup(t, "s.py", "x=0\nwhile True:\n    x+=1\n")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 300, TLMS: 300}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictTL {
		t.Fatalf("verdict %s want TL (cpu %d)", res.Verdict, res.CPUms)
	}
}

func TestParentCancellationIsNotSolutionFailure(t *testing.T) {
	sol, input := setup(t, "s.py", "x=0\nwhile True:\n    x+=1\n")
	r := newRunner(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	res, err := r.Run(ctx, Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 60000, TLMS: 60000}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent cancellation must be returned as a context error, got verdict=%s err=%v", res.Verdict, err)
	}
	if res.Verdict == model.VerdictRE || res.Verdict == model.VerdictTL || res.Verdict == model.VerdictML {
		t.Fatalf("harness cancellation became a solution failure: %+v", res)
	}
}

func TestCppCompilesAndRuns(t *testing.T) {
	src := "#include <iostream>\nint main(){int a,b;std::cin>>a>>b;std::cout<<a*b;}\n"
	sol, input := setup(t, "s.cpp", src)
	r := newRunner(t)
	if err := r.Prepare(context.Background(), sol); err != nil {
		t.Skipf("no working g++: %v", err)
	}
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictOK || strings.TrimSpace(res.Stdout) != "6" {
		t.Fatalf("verdict %s stdout %q stderr %s", res.Verdict, res.Stdout, res.Stderr)
	}
}

func TestBrokenCppIsCE(t *testing.T) {
	sol, input := setup(t, "s.cpp", "int main( { broken")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictCE {
		t.Fatalf("verdict %s want CE", res.Verdict)
	}
}

func TestCompare(t *testing.T) {
	if v, _ := Compare("1 2\n", "1\n2\n"); v != model.VerdictOK {
		t.Fatal("token comparison must ignore layout")
	}
	if v, _ := Compare("1 2", "1 3"); v != model.VerdictWA {
		t.Fatal("different answers must be WA")
	}
	if v, _ := Compare("1 2", "1 2 3"); v != model.VerdictWA {
		t.Fatal("extra tokens must be WA")
	}
}

func TestMemoryLimitFromPeakRSS(t *testing.T) {
	// 300 MiB touched page by page must exceed a 256 MiB limit and pass a 512 one.
	sol, input := setup(t, "s.py", "b=bytearray(300<<20)\nprint(len(b))\n")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 4000, TLMS: 8000, MemoryMB: 256}})
	if err != nil {
		t.Fatal(err)
	}
	if res.PeakRSSMB == 0 {
		t.Skip("peak RSS not reported on this platform")
	}
	if res.Verdict != model.VerdictML {
		t.Fatalf("want ML, got %s with peak %d MiB", res.Verdict, res.PeakRSSMB)
	}
	res, err = r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 4000, TLMS: 8000, MemoryMB: 512}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictOK {
		t.Fatalf("want OK under a 512 MiB limit, got %s (%s)", res.Verdict, res.Stderr)
	}
}

func TestSanitizeReportsOverflowAndBounds(t *testing.T) {
	sol, input := setup(t, "s.cpp", "#include <iostream>\nint a[10];\nint main(){int n;std::cin>>n;int s=1;for(int i=0;i<n;i++)s*=1000003;a[n]=s;std::cout<<a[n];}\n")
	if err := os.WriteFile(input, []byte("12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newRunner(t)
	rep, err := r.Sanitize(context.Background(), sol, input, 0)
	if err != nil {
		t.Skipf("sanitizers unavailable: %v", err)
	}
	if !strings.Contains(rep, "signed integer overflow") || !strings.Contains(rep, "out of bounds") {
		t.Fatalf("report lacks the two findings:\n%s", rep)
	}
	if strings.Contains(rep, r.BinDir) {
		t.Fatalf("cache path leaked into the report:\n%s", rep)
	}
	sol2, input2 := setup(t, "ok.cpp", "#include <iostream>\nint main(){int n;std::cin>>n;std::cout<<n+1;}\n")
	rep, err = r.Sanitize(context.Background(), sol2, input2, 0)
	if err != nil || rep != "" {
		t.Fatalf("clean program must give an empty report, got %q %v", rep, err)
	}
}

func TestRunResultIsCachedByInputAndSource(t *testing.T) {
	// The script leaves a mark per execution, so the file length counts how
	// many times the interpreter really ran.
	sol, input := setup(t, "s.py", "open('mark','a').write('x')\nprint(input())\n")
	r := newRunner(t)
	spec := Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}}
	for i := 0; i < 3; i++ {
		res, err := r.Run(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if res.Verdict != model.VerdictOK || strings.TrimSpace(res.Stdout) != "2 3" {
			t.Fatalf("run %d: verdict %s stdout %q", i, res.Verdict, res.Stdout)
		}
	}
	marks, _ := os.ReadFile(filepath.Join(r.WorkDir, "mark"))
	if len(marks) != 1 {
		t.Fatalf("interpreter ran %d times, want 1 (cache miss on identical input)", len(marks))
	}
	// A different input is a different key.
	if err := os.WriteFile(input, []byte("5 6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != "5 6" {
		t.Fatalf("cache served a stale result: %q", res.Stdout)
	}
	marks, _ = os.ReadFile(filepath.Join(r.WorkDir, "mark"))
	if len(marks) != 2 {
		t.Fatalf("interpreter ran %d times, want 2", len(marks))
	}
	// A different source with the same input is a different key too.
	sol2 := sol
	sol2.Source += "\n# v2\n"
	if err := os.WriteFile(sol2.Path, []byte(sol2.Source), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Spec{Sol: sol2, Input: input, Limits: spec.Limits}); err != nil {
		t.Fatal(err)
	}
	marks, _ = os.ReadFile(filepath.Join(r.WorkDir, "mark"))
	if len(marks) != 3 {
		t.Fatalf("interpreter ran %d times, want 3", len(marks))
	}
}

func TestCacheSkipsHarnessFailures(t *testing.T) {
	sol, input := setup(t, "s.cpp", "int main( { }")
	r := newRunner(t)
	res, err := r.Run(context.Background(), Spec{Sol: sol, Input: input, Limits: model.Limits{TimeMS: 2000, TLMS: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != model.VerdictCE {
		t.Fatalf("verdict %s", res.Verdict)
	}
	entries, _ := os.ReadDir(r.CacheDir)
	if len(entries) != 0 {
		t.Fatalf("a compile error was cached: %v", entries)
	}
}
