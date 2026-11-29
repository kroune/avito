// Package fuzz is the harness-side tests generator: it drives the task spec's
// generator profile by profile, seed by seed, and pushes every input through
// the same gate as the model's inputs, against every wrong solution of the
// task that has no server HACKED yet. It costs no model tokens. Forensics over
// local candidates showed most of them were found by brute force the model wrote
// by hand inside its turns; this package takes that work over, and the attack
// prompt tells the model what was already covered.
//
// A generator execution failure, generated input rejected by ValidatorIO, or
// reference failure is a spec diagnosis case: the fuzzer records the exact
// failure and current bytes, skips the profile and invokes bounded resynthesis.
package fuzz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hackagent/internal/model"
	"hackagent/internal/prompts"
	"hackagent/internal/sched"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// Fuzzer runs one goroutine per task.
type Fuzzer struct {
	Spec  *spec.Synth
	Gate  *verify.Gate
	Store *store.Store
	// Solved reports only server-confirmed hacks in production. Without it the
	// local-only test setup falls back to locally accepted candidates.
	Solved func(taskID int, target string) bool
	// Sched, when set, is acquired at fuzz priority around every gate check
	// so that fuzz work never takes the slots reserved for the model's.
	Sched   *sched.Scheduler
	WorkDir string
	// MaxInputs bounds the generated inputs per task; zero means no bound:
	// the fuzzer is background filler that only uses runner slots the model
	// does not need, so it keeps drawing until its profiles are exhausted,
	// every pair is proven, MaxWall elapses or the run ends.
	MaxInputs int
	// MaxWall bounds one task's fuzzing from its start; zero means no bound.
	MaxWall time.Duration
	// HeadStart is how long the pair workers of a task wait for the fuzzer
	// before their first model call; default 90 s. The fuzzer keeps running
	// after it.
	HeadStart time.Duration
	// MaxResynth bounds spec re-syntheses per task per run; default 2.
	MaxResynth int
	// Resynth, when set, is called with the failing case; nil disables the
	// feedback arrow (no model available).
	Resynth func(ctx context.Context, t model.Task, f spec.Failure) (string, error)
	Logf    func(string, ...any)

	statuses sync.Map // task ID -> *Status
}

// Status is the per-task progress the attack prompt reads.
type Status struct {
	mu       sync.Mutex
	profiles []string
	tried    map[string]int            // reference-accepted inputs per profile
	refFail  map[string]int            // reference failures per profile
	survived map[string]map[string]int // target -> profile -> agreed with reference
	proofs   map[string]string         // target -> profile that produced a local candidate
	skipped  map[string]string         // profile -> reason
	running  bool
	produced int
	resynths int
}

func newStatus() *Status {
	return &Status{
		tried: map[string]int{}, refFail: map[string]int{},
		survived: map[string]map[string]int{}, proofs: map[string]string{}, skipped: map[string]string{},
		running: true,
	}
}

// Status returns the task's status, creating an empty one.
func (f *Fuzzer) Status(taskID int) *Status {
	v, _ := f.statuses.LoadOrStore(taskID, newStatus())
	return v.(*Status)
}

// Snapshot renders the status for one target as the prompt wants it.
func (s *Status) Snapshot(target string) *prompts.FuzzStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &prompts.FuzzStatus{Running: s.running, TaskProofs: len(s.proofs)}
	for _, p := range s.profiles {
		out.Profiles = append(out.Profiles, prompts.FuzzProfile{
			Name: p, Tried: s.tried[p], Survived: s.survived[target][p], Skipped: s.skipped[p],
		})
		out.RefFailures += s.refFail[p]
	}
	return out
}

// Summary is one line for logs and the report.
func (s *Status) Summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tried := 0
	var parts []string
	for _, p := range s.profiles {
		tried += s.tried[p]
		parts = append(parts, fmt.Sprintf("%s=%d", p, s.tried[p]))
	}
	var proven []string
	for t, p := range s.proofs {
		proven = append(proven, t+"("+p+")")
	}
	return fmt.Sprintf("produced %d, reference-accepted %d [%s], reference failures %d, resynths %d, local candidates %d %v",
		s.produced, tried, strings.Join(parts, " "), sumMap(s.refFail), s.resynths, len(s.proofs), proven)
}

// Counts returns produced/reference-accepted input totals and local candidates.
func (s *Status) Counts() (produced, accepted, proofs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.produced, sumMap(s.tried), len(s.proofs)
}

func sumMap(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// Run fuzzes one task until its pairs are all proven, the input budget is
// spent, every profile is exhausted or ctx ends. ready is closed once the
// head start has elapsed or the fuzzer finished, whichever comes first; the
// task's pair workers wait on it. It is safe to pass nil.
func (f *Fuzzer) Run(ctx context.Context, t model.Task, ready chan<- struct{}) {
	st := f.Status(t.ID)
	var once sync.Once
	release := func() {
		once.Do(func() {
			if ready != nil {
				close(ready)
			}
		})
	}
	defer release()
	defer func() {
		st.mu.Lock()
		st.running = false
		st.mu.Unlock()
	}()

	specPath := f.Spec.Cached(t)
	if specPath == "" {
		f.logf("[fuzz %d] no spec, nothing to draw from", t.ID)
		return
	}
	head := f.HeadStart
	if head <= 0 {
		head = 90 * time.Second
	}
	timer := time.AfterFunc(head, release)
	defer timer.Stop()

	profiles, err := f.loadProfiles(ctx, specPath)
	if err != nil {
		f.logf("[fuzz %d] %v", t.ID, err)
		return
	}
	st.mu.Lock()
	st.profiles = profiles
	st.mu.Unlock()

	maxInputs := f.MaxInputs
	if f.MaxWall > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.MaxWall)
		defer cancel()
	}
	maxResynth := f.MaxResynth
	if maxResynth <= 0 {
		maxResynth = 2
	}
	dir := filepath.Join(f.WorkDir, "fuzz", fmt.Sprintf("%d", t.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.logf("[fuzz %d] %v", t.ID, err)
		return
	}

	if maxInputs > 0 {
		f.logf("[fuzz %d] start: profiles %s, up to %d inputs, head start %s", t.ID, strings.Join(profiles, ">"), maxInputs, head)
	} else {
		f.logf("[fuzz %d] start: profiles %s, unbounded, head start %s, wall %s", t.ID, strings.Join(profiles, ">"), head, f.MaxWall)
	}
	exhausted := map[string]bool{}
	dupStreak := map[string]int{}
	// repair gives every spec-originated failure the same bounded feedback
	// path: generation errors, validation disagreement and reference failures.
	repair := func(profile string, failure spec.Failure) bool {
		exhausted[profile] = true
		if f.Resynth == nil || st.resynths >= maxResynth {
			return false
		}
		newPath, ok := f.resynth(ctx, t, st, specPath, failure)
		if !ok {
			return false
		}
		specPath = newPath
		if ps, err := f.loadProfiles(ctx, specPath); err == nil {
			profiles = ps
			st.mu.Lock()
			st.profiles = ps
			st.mu.Unlock()
		}
		exhausted = map[string]bool{}
		dupStreak = map[string]int{}
		return true
	}
	produced := 0
	for seed := 0; (maxInputs <= 0 || produced < maxInputs) && ctx.Err() == nil; seed++ {
		progress := false
		for _, profile := range profiles {
			if ctx.Err() != nil || (maxInputs > 0 && produced >= maxInputs) {
				break
			}
			if exhausted[profile] {
				continue
			}
			if f.allProven(t) {
				f.logf("[fuzz %d] every pair proven, stopping", t.ID)
				return
			}
			raw, err := spec.Generate(ctx, specPath, seed, profile)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				failure := spec.Failure{
					Source: "fuzz", Case: fmt.Sprintf("profile %s seed %d / generate", profile, seed),
					Want: "GeneratorIO emits one timely, bounded input through spec(IO&)",
					Got:  err.Error(), Profile: profile, Seed: seed,
				}
				f.Spec.RecordFailure(t.ID, failure)
				f.skip(st, t, profile, "generate failed: "+err.Error())
				if repair(profile, failure) {
					// A successful replacement counts as progress even though
					// the failed generation produced no bytes. Start the next
					// bounded seed round with the new spec immediately.
					progress = true
					break
				}
				continue
			}
			progress = true
			produced++
			st.mu.Lock()
			st.produced = produced
			st.mu.Unlock()
			inPath := filepath.Join(dir, fmt.Sprintf("%s-%04d.in", profile, seed))
			if err := os.WriteFile(inPath, raw, 0o644); err != nil {
				f.logf("[fuzz %d] %v", t.ID, err)
				return
			}
			sum := sha256.Sum256(raw)
			sha := hex.EncodeToString(sum[:12])

			var targets []model.Solution
			for _, w := range t.Wrong {
				if f.isSolved(t.ID, w.Name) {
					continue
				}
				if f.Store.MarkSeen(t.ID, w.Name, sha) {
					targets = append(targets, w)
				}
			}
			if len(targets) == 0 {
				// A deterministic profile repeats itself; three repeats in a
				// row and it has nothing left to say.
				dupStreak[profile]++
				if dupStreak[profile] >= 3 {
					exhausted[profile] = true
				}
				continue
			}
			dupStreak[profile] = 0

			outcome, failure := f.gateAll(ctx, t, st, profile, seed, inPath, raw, targets)
			if outcome == outcomeSpecBug || outcome == outcomeInvalid {
				if repair(profile, failure) {
					break
				}
			}
		}
		if !progress {
			break
		}
	}
	f.logf("[fuzz %d] done: %s", t.ID, st.Summary())
}

type outcome int

const (
	outcomeOK outcome = iota
	// outcomeSpecBug: the reference failed on the input.
	outcomeSpecBug
	// outcomeInvalid: ValidatorIO rejected the generated input or failed to
	// execute; both need spec diagnosis and neither is blindly resubmitted.
	outcomeInvalid
)

// gateAll pushes one input through the gate for every claimed target and
// records what happened. The first gate result decides whether the input
// itself was sound; the reference verdict is the same for every target.
func (f *Fuzzer) gateAll(ctx context.Context, t model.Task, st *Status, profile string, seed int, inPath string, raw []byte, targets []model.Solution) (outcome, spec.Failure) {
	gateDir := filepath.Join(filepath.Dir(inPath), "gate")
	_ = os.MkdirAll(gateDir, 0o755)
	counted := false
	for _, target := range targets {
		if ctx.Err() != nil {
			return outcomeOK, spec.Failure{}
		}
		if f.Sched != nil {
			if err := f.Sched.Acquire(ctx, sched.Fuzz); err != nil {
				return outcomeOK, spec.Failure{}
			}
		}
		if err := f.Gate.Runner.Prepare(ctx, target); err != nil {
			if f.Sched != nil {
				f.Sched.Release(sched.Fuzz)
			}
			continue
		}
		ver, err := f.Gate.Check(ctx, t, target, inPath, "fuzz:"+profile, gateDir)
		if f.Sched != nil {
			f.Sched.Release(sched.Fuzz)
		}
		if err != nil {
			f.logf("[fuzz %d] gate error on %s seed %d for %s: %v", t.ID, profile, seed, target.Name, err)
			continue
		}
		ev := ver.Candidate.Evidence
		if ver.Kind == verify.RejectAlreadyProven || ver.Kind == verify.RejectTargetExecution {
			// Server progress and target compilation/execution failures say
			// nothing about the task spec, even when RefVerdict is empty.
			continue
		}
		if !counted {
			counted = true
			switch ver.Kind {
			case verify.RejectReferenceExecution:
				f.logf("[fuzz %d] reference could not run: %s", t.ID, ver.Reason)
				return outcomeOK, spec.Failure{}
			case verify.RejectReferenceFailure:
				st.mu.Lock()
				st.refFail[profile]++
				st.mu.Unlock()
				f.logf("[fuzz %d] SPEC BUG: reference %s on %s seed %d (%d bytes): %s", t.ID, ev.RefVerdict, profile, seed, len(raw), ver.Reason)
				got := "reference " + string(ev.RefVerdict) + ": " + ver.Reason
				failure := spec.Failure{Source: "fuzz", Case: fmt.Sprintf("profile %s seed %d / reference", profile, seed), Want: "the author's solution runs OK within the limits on every generated input; diagnose generation and profile sizing", Got: got, Profile: profile, Seed: seed, Input: string(raw)}
				f.Spec.RecordFailure(t.ID, failure)
				return outcomeSpecBug, failure
			case verify.RejectInputSize, verify.RejectInputBytes, verify.RejectValidation, verify.RejectSpecExecution:
				f.skip(st, t, profile, "generated input rejected: "+ver.Reason)
				failure := spec.Failure{Source: "fuzz", Case: fmt.Sprintf("profile %s seed %d / validate", profile, seed), Want: "every generated input passes task size rules, ValidatorIO and judge byte rules, or the spec is diagnosed if execution failed", Got: ver.Reason, Profile: profile, Seed: seed, Input: string(raw)}
				f.Spec.RecordFailure(t.ID, failure)
				return outcomeInvalid, failure
			default:
				if ev.RefVerdict == model.VerdictOK {
					st.mu.Lock()
					st.tried[profile]++
					st.mu.Unlock()
				}
			}
		}
		if ver.Accepted {
			cand := f.Store.KeepInput(t.ID, target.Name, ver.Candidate)
			cand.Strategy = "fuzz:" + profile
			cand.Artifact = "fuzz"
			cand.Accepted = true
			cand.Hypothesis = fmt.Sprintf("fuzzer profile %s seed %d", profile, seed)
			cand.CreatedAt = time.Now()
			if err := f.Store.Append(cand); err != nil {
				f.logf("[fuzz %d] store: %v", t.ID, err)
				continue
			}
			st.mu.Lock()
			st.proofs[target.Name] = profile
			st.mu.Unlock()
			f.logf("[%d-%s] LOCAL CANDIDATE by fuzz:%s seed %d: verdict=%s margin=%.2f size=%dB",
				t.ID, strings.TrimPrefix(target.Name, fmt.Sprintf("%d-", t.ID)), profile, seed,
				cand.Evidence.TargetVerdict, cand.Evidence.Margin, cand.InputBytes)
			continue
		}
		if ver.Fallback {
			cand := f.Store.KeepInput(t.ID, target.Name, ver.Candidate)
			cand.Strategy = "fuzz:" + profile
			cand.Artifact = "fuzz"
			cand.Accepted = false
			cand.Fallback = true
			cand.Reject = "fallback: " + cand.Notes
			cand.Hypothesis = fmt.Sprintf("fuzzer profile %s seed %d", profile, seed)
			cand.CreatedAt = time.Now()
			if kept, err := f.Store.KeepFallback(cand); err == nil && kept {
				f.logf("[%d-%s] FALLBACK kept by fuzz:%s seed %d: %s",
					t.ID, strings.TrimPrefix(target.Name, fmt.Sprintf("%d-", t.ID)), profile, seed, cand.Notes)
			}
		}
		if ev.TargetVerdict == model.VerdictOK || ev.TargetVerdict == model.VerdictWA {
			// Same answer, or a difference the checker did not confirm.
			st.mu.Lock()
			if st.survived[target.Name] == nil {
				st.survived[target.Name] = map[string]int{}
			}
			st.survived[target.Name][profile]++
			st.mu.Unlock()
		}
	}
	return outcomeOK, spec.Failure{}
}

// resynth sends the spec back to synthesis with the failing input. It
// returns the new spec path when a new one was installed.
func (f *Fuzzer) resynth(ctx context.Context, t model.Task, st *Status, specPath string, failure spec.Failure) (string, bool) {
	st.mu.Lock()
	st.resynths++
	n := st.resynths
	st.mu.Unlock()
	f.logf("[fuzz %d] re-synthesising the spec (%d of max) after %s: %s", t.ID, n, failure.Case, failure.Got)
	newPath, err := f.Resynth(ctx, t, failure)
	if err != nil {
		f.logf("[fuzz %d] re-synthesis failed, keeping the old spec: %v", t.ID, err)
		return specPath, false
	}
	f.logf("[fuzz %d] new spec installed at %s", t.ID, newPath)
	return newPath, true
}

func (f *Fuzzer) isSolved(taskID int, target string) bool {
	if f.Solved != nil {
		return f.Solved(taskID, target)
	}
	_, ok := f.Store.Best(taskID, target)
	return ok
}

func (f *Fuzzer) skip(st *Status, t model.Task, profile, reason string) {
	st.mu.Lock()
	st.skipped[profile] = reason
	st.mu.Unlock()
	f.logf("[fuzz %d] skipping profile %s: %s", t.ID, profile, reason)
}

// loadProfiles lists the spec's profiles with the required ones first, in
// their priority order, then whatever extra the spec declares.
func (f *Fuzzer) loadProfiles(ctx context.Context, specPath string) ([]string, error) {
	declared, err := spec.Profiles(ctx, specPath)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, p := range declared {
		have[p] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range spec.RequiredProfiles {
		if have[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	for _, p := range declared {
		if !seen[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *Fuzzer) allProven(t model.Task) bool {
	for _, w := range t.Wrong {
		if !f.isSolved(t.ID, w.Name) {
			return false
		}
	}
	return true
}

func (f *Fuzzer) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}
