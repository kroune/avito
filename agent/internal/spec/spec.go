// Package spec synthesises, validates and runs one C++ bidirectional input
// description per task. The model writes only void spec(IO&); harness-owned
// ValidatorIO (testlib) and GeneratorIO (jngen) execute that same function.
// Generator/validator format disagreement is therefore impossible by
// construction: both directions share every read/write, line and constraint.
//
// Cached artifacts are immutable <id>-<sourcehash>.cpp/.spec pairs under a
// version directory. An atomically replaced <id>.current manifest selects the
// pair, so readers and workspace copies never mix generations. The executable
// is the production interface:
//
//	spec validate <file>     exit 0 valid / 1 invalid / 2 spec or harness error
//	spec gen <seed> <profile>
//	spec profiles
//
// The mechanical floor checks samples, malformed mutations, every profile,
// reference-solution survival and seed variety. Failures are appended to
// <id>.failures.jsonl; the last 12 and the current failing input are concrete
// feedback for a bounded synthesis retry.
package spec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/synth"
)

// RequiredProfiles are the generator's profiles. max_degenerate is maximal
// sizes with degenerate payload (one repeated value, one repeated letter,
// path/star trees): the shape that makes quadratic string, hash and sort
// code slow, which max_size with random payload never reaches.
var RequiredProfiles = []string{"boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size", "max_degenerate"}

const (
	defaultMaxAttempts = 3
	synthWall          = 8 * time.Minute
	artifactName       = "spec.cpp"
	binarySuffix       = ".spec"
	contract           = "spec.cpp contains exactly one task-specific void spec(IO&) function. The harness compiles it with C++17 against its own ValidatorIO (testlib) and GeneratorIO (jngen). ./spec.bin validate <file> exits 0 for valid input, 1 for malformed or constraint-violating input, and 2 for a spec/harness error. ./spec.bin gen <seed> <profile> emits an input through the same function and ./spec.bin profiles lists boundary_min, boundary_max, degenerate, tiny, small, random, max_size, max_degenerate. The body uses io.integer/size/array/token/tree/eoln/eof/ensure; if (io.is_gen()) is reserved for exceptional constructive output."
	// FloorSeeds is how many seeds per profile the floor samples.
	FloorSeeds       = 5
	maxFailuresShown = 12
)

// Synth produces validated C++ specs with the agent loop and caches them.
type Synth struct {
	LLM      *llm.Client
	Runner   runner.Runner
	Dir      string
	Logf     func(string, ...any)
	MaxTurns int
	// MaxAttempts bounds complete writer/floor attempts, default 3.
	MaxAttempts int
	Arbiter     synth.Arbiter
	// LastResult is the outcome of the most recent synthesis of any task. It
	// is shared, so concurrent Ensure callers must use Result instead.
	LastResult synth.Result

	taskLocks      sync.Map // task ID -> *sync.Mutex, serialises live replacement
	failureLocks   sync.Map // task ID -> *sync.Mutex, serialises JSONL appends
	reinstallLocks sync.Map // task ID -> *sync.Mutex, serialises harness re-installs
	resultMu       sync.Mutex
	results        sync.Map // task ID -> synth.Result of the latest synthesis
}

// Result returns the outcome of the latest synthesis of one task. It is safe
// under concurrent Ensure calls for distinct tasks, unlike LastResult.
func (s *Synth) Result(taskID int) (synth.Result, bool) {
	v, ok := s.results.Load(taskID)
	if !ok {
		return synth.Result{}, false
	}
	return v.(synth.Result), true
}

// Failure is one recorded rejection or runtime diagnosis of a spec.
type Failure struct {
	Time    time.Time `json:"time"`
	Source  string    `json:"source"` // floor, arbiter, fuzz
	Attempt int       `json:"attempt,omitempty"`
	Case    string    `json:"case"`
	Want    string    `json:"want,omitempty"`
	Got     string    `json:"got,omitempty"`
	Profile string    `json:"profile,omitempty"`
	Seed    int       `json:"seed,omitempty"`
	Input   string    `json:"input,omitempty"`
}

type state struct {
	failures []Failure
	current  *Failure
}

func (s *Synth) manifestPath(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".current")
}

func (s *Synth) currentVersion(taskID int) string {
	raw, err := os.ReadFile(s.manifestPath(taskID))
	if err != nil {
		return ""
	}
	version := strings.TrimSpace(string(raw))
	if version == "" || filepath.Base(version) != version || version == "." || version == ".." {
		return ""
	}
	return version
}

func (s *Synth) versionPaths(taskID int, version string) (string, string) {
	base := fmt.Sprintf("%d-%s", taskID, version)
	dir := filepath.Join(s.Dir, "versions", strconv.Itoa(taskID), version)
	return filepath.Join(dir, base+".cpp"), filepath.Join(dir, base+binarySuffix)
}

// Clear deselects the current version. Immutable versions remain available to
// readers that already received their paths and for crash recovery/auditing.
func (s *Synth) Clear(taskID int) error {
	err := os.Remove(s.manifestPath(taskID))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SourceForBinary maps a cached executable back to its one task source.
func SourceForBinary(path string) string {
	if strings.HasSuffix(path, binarySuffix) {
		return strings.TrimSuffix(path, binarySuffix) + ".cpp"
	}
	return ""
}

func (s *Synth) FailuresPath(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".failures.jsonl")
}

// Cached returns one immutable, coherent source/executable generation. Old
// unversioned Python and separately installed C++ files are not selected.
func (s *Synth) Cached(t model.Task) string {
	version := s.currentVersion(t.ID)
	if version == "" {
		return ""
	}
	if !strings.HasSuffix(version, "-"+HarnessHash()) {
		// Built against another embedded harness: the executable's generator
		// or validator differs from what the Go side expects. Recompile the
		// retained source once; no model call is involved.
		// Not the task lock: Ensure calls Cached while holding it. Install
		// publishes atomically, so two reinstalls of the same source only
		// cost a duplicate compile.
		mu := lockMap(&s.reinstallLocks, t.ID)
		mu.Lock()
		p := s.reinstallStale(context.Background(), t)
		mu.Unlock()
		if p == "" {
			return ""
		}
		s.logf("spec: task %d re-installed against the current harness: %s", t.ID, p)
		version = s.currentVersion(t.ID)
	}
	source, binary := s.versionPaths(t.ID, version)
	ss, err := os.Stat(source)
	if err != nil || ss.Size() == 0 {
		return ""
	}
	bs, err := os.Stat(binary)
	if err != nil || bs.Size() == 0 || !bs.Mode().IsRegular() || bs.Mode().Perm()&0o111 == 0 {
		return ""
	}
	return binary
}

// Ensure returns a floor-validated compiled spec, synthesising it when absent.
// Per-task locking prevents concurrent Ensure/Resynth workspace deletion and
// live-file replacement races.
func (s *Synth) Ensure(ctx context.Context, t model.Task) (string, error) {
	mu := s.taskLock(t.ID)
	mu.Lock()
	defer mu.Unlock()
	return s.ensureLocked(ctx, t)
}

func (s *Synth) ensureLocked(ctx context.Context, t model.Task) (string, error) {
	if len(t.Samples) == 0 {
		return "", fmt.Errorf("spec: task %d has no samples to validate against", t.ID)
	}
	if s.Runner == nil {
		return "", errors.New("spec: no runner")
	}
	if p := s.Cached(t); p != "" {
		err := s.floor(ctx, t, &state{}, p)
		if err == nil {
			return p, nil
		}
		var ce *synth.CaseError
		if !errors.As(err, &ce) {
			return "", err
		}
		manifest := s.manifestPath(t.ID)
		_ = os.Rename(manifest, manifest+".rejected")
		s.logf("spec: cached spec for task %d failed the floor (%v), deselected; immutable version retained for diagnosis", t.ID, err)
		s.RecordFailure(t.ID, failureOf("floor", 0, ce))
	}
	return s.synthesiseLocked(ctx, t, nil)
}

// Resynth sends the current generator, validation or reference failure back to
// the writer. It does not blindly require the bytes to be rejected: the model
// must diagnose whether generation, validation, or its size policy was wrong.
// The old executable remains live until a replacement passes the full floor.
func (s *Synth) Resynth(ctx context.Context, t model.Task, f Failure) (string, error) {
	mu := s.taskLock(t.ID)
	mu.Lock()
	defer mu.Unlock()
	return s.synthesiseLocked(ctx, t, &f)
}

func (s *Synth) synthesiseLocked(ctx context.Context, t model.Task, current *Failure) (string, error) {
	if s.LLM == nil {
		return "", errors.New("spec: no LLM client")
	}
	workRoot := filepath.Join(s.Dir, "work")
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		return "", err
	}
	// synth.Run recreates its workspace. Process-unique directories prevent a
	// second hackagent process from deleting an active writer's files.
	wsDir, err := os.MkdirTemp(workRoot, strconv.Itoa(t.ID)+"-")
	if err != nil {
		return "", err
	}
	res, err := synth.Run(ctx, s.options(), t, s.specWith(current), wsDir)
	s.resultMu.Lock()
	s.LastResult = res
	s.resultMu.Unlock()
	s.results.Store(t.ID, res)
	for i, rej := range res.Rejections {
		switch {
		case strings.HasPrefix(rej, "case arbiter"):
			s.RecordFailure(t.ID, Failure{Time: time.Now(), Source: "arbiter", Attempt: i + 1, Case: rej})
		case strings.HasPrefix(rej, "case artifact"):
			s.RecordFailure(t.ID, Failure{Time: time.Now(), Source: "floor", Attempt: i + 1,
				Case: "artifact location", Got: rej, Want: "the declared spec.cpp artifact exists and is readable"})
		}
	}
	if err != nil {
		return "", err
	}
	path, err := s.install(ctx, t, res.Artifact)
	if err != nil {
		return "", err
	}
	s.logf("[spec %d] installed %s (attempts %d, writer %d/%d tokens, arbiter %d/%d)",
		t.ID, path, res.Attempts, res.Usage.InputTokens, res.Usage.OutputTokens, res.Arbiter.InputTokens, res.Arbiter.OutputTokens)
	return path, nil
}

func (s *Synth) Spec() synth.Spec { return s.specWith(nil) }

func (s *Synth) specWith(current *Failure) synth.Spec {
	return synth.Spec{
		Kind: "spec", Artifact: artifactName, Contract: contract,
		Seed: func(_ context.Context, t model.Task, ws *agent.Workspace) (any, error) {
			st := &state{failures: s.loadFailures(t.ID), current: current}
			return st, seedWorkspace(t, ws, st)
		},
		System: systemPrompt,
		Task:   func(t model.Task, st any) string { return taskPrompt(t, st.(*state)) },
		Validate: func(ctx context.Context, t model.Task, st any, artifact string) error {
			if src, rerr := os.ReadFile(artifact); rerr == nil {
				promises := Promises(t.Statement)
				if missing := MissingPromises(string(src), promises); len(missing) > 0 {
					var lines []string
					for _, tag := range missing {
						var k int
						fmt.Sscanf(tag, "P%d", &k)
						lines = append(lines, tag+": "+promises[k-1])
					}
					return &CaseError{Case: "promises / coverage",
						Want: "every numbered promise of the statement is referenced in spec.cpp: an io.ensure whose reason starts with the tag, or a `// Pk: implied by ...` comment naming the call that enforces it (or why it does not constrain the input)",
						Got:  "no mention of " + strings.Join(lines, "; ")}
				}
			}
			binary := artifact + ".bin"
			if err := Compile(ctx, artifact, binary); err != nil {
				var compileErr *CompileError
				if errors.As(err, &compileErr) {
					return &CaseError{Case: "compile", Want: "one C++17 void spec(IO&) using only the harness IO contract", Got: compileErr.Diagnostics}
				}
				return err
			}
			err := s.floor(ctx, t, st.(*state), binary)
			var ce *synth.CaseError
			if errors.As(err, &ce) {
				s.RecordFailure(t.ID, failureOf("floor", 0, ce))
			}
			return err
		},
		Feedback: func(verr error, ev agent.Event, round int) string {
			return feedbackPrompt(verr, ev, round, s.maxAttempts())
		},
	}
}

func (s *Synth) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return defaultMaxAttempts
}

func (s *Synth) options() synth.Options {
	turns := s.MaxTurns
	if turns <= 0 {
		turns = 12
	}
	attempts := s.maxAttempts()
	if attempts < 1 {
		attempts = 1
	}
	return synth.Options{LLM: s.LLM, Logf: s.Logf, MaxTurns: turns,
		MaxRounds: attempts - 1, MaxAttempts: attempts, Wall: synthWall, Arbiter: s.Arbiter}
}

// Install compiles and selects a coherent immutable version. It is exported
// for explicit local-only fixtures/tooling as well as production synthesis.
func (s *Synth) Install(ctx context.Context, t model.Task, src string) (string, error) {
	mu := s.taskLock(t.ID)
	mu.Lock()
	defer mu.Unlock()
	return s.install(ctx, t, src)
}

// install builds source and executable together in an invisible temporary
// directory, atomically publishes that complete version, then atomically moves
// the manifest. A crash at any earlier point leaves the previous pair selected.
func (s *Synth) install(ctx context.Context, t model.Task, src string) (string, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	version := fmt.Sprintf("%x-%s", sha256.Sum256(raw), HarnessHash())
	versionRoot := filepath.Join(s.Dir, "versions", strconv.Itoa(t.ID))
	if err := os.MkdirAll(versionRoot, 0o755); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(versionRoot, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	finalSource, finalBinary := s.versionPaths(t.ID, version)
	finalDir := filepath.Dir(finalSource)
	tmpSource := filepath.Join(tmpDir, filepath.Base(finalSource))
	tmpBinary := filepath.Join(tmpDir, filepath.Base(finalBinary))
	if err := os.WriteFile(tmpSource, raw, 0o644); err != nil {
		return "", err
	}
	if err := Compile(ctx, tmpSource, tmpBinary); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpBinary, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		// Another process may have published the identical source hash. It is
		// usable only if its complete pair is present; otherwise preserve the
		// previous manifest and report the failed installation.
		if st, statErr := os.Stat(finalBinary); statErr != nil || st.Size() == 0 {
			return "", err
		}
	}
	if err := writeAtomic(s.manifestPath(t.ID), []byte(version+"\n"), 0o644); err != nil {
		return "", err
	}
	return finalBinary, nil
}

func writeAtomic(path string, raw []byte, mode os.FileMode) error {
	fh, err := os.CreateTemp(filepath.Dir(path), ".atomic-*")
	if err != nil {
		return err
	}
	tmp := fh.Name()
	defer os.Remove(tmp)
	if err = fh.Chmod(mode); err == nil {
		_, err = fh.Write(raw)
	}
	if closeErr := fh.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Synth) RecordFailure(taskID int, f Failure) {
	mu := lockMap(&s.failureLocks, taskID)
	mu.Lock()
	defer mu.Unlock()
	if f.Time.IsZero() {
		f.Time = time.Now()
	}
	if len(f.Input) > 2000 {
		f.Input = f.Input[:2000] + "…"
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		s.logf("spec: record task %d failure history: %v", taskID, err)
		return
	}
	fh, err := os.OpenFile(s.FailuresPath(taskID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.logf("spec: record task %d failure history at %s: %v", taskID, s.FailuresPath(taskID), err)
		return
	}
	defer fh.Close()
	raw, err := json.Marshal(f)
	if err != nil {
		s.logf("spec: encode task %d failure history: %v", taskID, err)
		return
	}
	if _, err := fh.Write(append(raw, '\n')); err != nil {
		s.logf("spec: append task %d failure history: %v", taskID, err)
	}
}

func (s *Synth) loadFailures(taskID int) []Failure {
	raw, err := os.ReadFile(s.FailuresPath(taskID))
	if err != nil {
		return nil
	}
	var out []Failure
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var f Failure
		if json.Unmarshal([]byte(ln), &f) == nil {
			out = append(out, f)
		}
	}
	return out
}

func failureOf(source string, attempt int, ce *synth.CaseError) Failure {
	return Failure{Time: time.Now(), Source: source, Attempt: attempt,
		Case: ce.Case, Want: ce.Want, Got: ce.Got, Input: ce.Target}
}

func (s *Synth) taskLock(taskID int) *sync.Mutex { return lockMap(&s.taskLocks, taskID) }

func lockMap(m *sync.Map, key int) *sync.Mutex {
	v, _ := m.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (s *Synth) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// reinstallStale recompiles the selected spec source when its executable was
// linked against another embedded harness, so a harness change costs one
// compile rather than a new model session. Returns the new binary or "".
func (s *Synth) reinstallStale(ctx context.Context, t model.Task) string {
	version := s.currentVersion(t.ID)
	if version == "" || strings.HasSuffix(version, "-"+HarnessHash()) {
		return ""
	}
	source, _ := s.versionPaths(t.ID, version)
	if st, err := os.Stat(source); err != nil || st.Size() == 0 {
		return ""
	}
	path, err := s.install(ctx, t, source)
	if err != nil {
		s.logf("spec: task %d stale version %s could not be re-installed: %v", t.ID, version, err)
		return ""
	}
	return path
}
