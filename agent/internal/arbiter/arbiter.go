// Package arbiter is an opt-in second opinion on an artifact that already
// passed the mechanical floor of synth: an agent with a shell that did not
// write the artifact reads the statement, writes its own tests, runs the
// artifact on them and either accepts or rejects with a counterexample.
//
// The arbiter is advisory. Whenever it cannot produce a verdict it can back
// up mechanically, it accepts: a reviewer that never finishes, a missing or
// malformed verdict.json, or a rejection whose claimed behaviour the artifact
// does not show when the harness re-runs it, all count as acceptance.
package arbiter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	specbuild "hackagent/internal/spec"
	"hackagent/internal/synth"
)

// LLM reviews artifacts with an agent session and implements synth.Arbiter.
type LLM struct {
	Client   *llm.Client
	Logf     func(string, ...any)
	MaxTurns int           // agent turns of the review, default 8
	Wall     time.Duration // wall clock of the review, default 4 minutes
}

var _ synth.Arbiter = (*LLM)(nil)

const (
	// verdictFile is the file the reviewer must write and declare final.
	verdictFile = "verdict.json"
	// runTimeout caps the confirmation run of the artifact, the same cap the
	// floor applies.
	runTimeout = 10 * time.Second
	// targetClip bounds the input echoed back to the writer.
	targetClip = 2000
	// wsSuffix is what synth appends to the writer's workspace to name ours.
	wsSuffix = "-arbiter"
)

// verdict is the shape of verdict.json.
type verdict struct {
	Verdict string `json:"verdict"`
	Case    string `json:"case"`
	Want    string `json:"want"`
	Got     string `json:"got"`
	Files   struct {
		Input  string `json:"input"`
		Ref    string `json:"ref"`
		Target string `json:"target"`
	} `json:"files"`
}

// Review runs one reviewer session in wsDir, which it recreates, and returns
// nil to accept the artifact or a *synth.CaseError to reject it. Any other
// error is a failure of the harness itself. The returned usage is the
// session's token consumption on every path.
func (a *LLM) Review(ctx context.Context, t model.Task, spec synth.Spec, _ any, artifact string, wsDir string) (llm.Usage, error) {
	var used llm.Usage
	if a.Client == nil {
		return used, errors.New("arbiter: no LLM client")
	}
	maxTurns := a.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 8
	}
	wall := a.Wall
	if wall <= 0 {
		wall = 4 * time.Minute
	}

	// Read the artifact before touching the directory: a caller that hands us
	// the writer's own workspace must not lose it.
	absArtifact, err := filepath.Abs(artifact)
	if err != nil {
		return used, err
	}
	absWS, err := filepath.Abs(wsDir)
	if err != nil {
		return used, err
	}
	if absArtifact == absWS || strings.HasPrefix(absArtifact, absWS+string(filepath.Separator)) {
		return used, fmt.Errorf("arbiter: artifact %s lives inside the arbiter workspace %s", artifact, wsDir)
	}
	source, err := os.ReadFile(absArtifact)
	if err != nil {
		return used, fmt.Errorf("arbiter: read artifact: %w", err)
	}
	if err := os.RemoveAll(absWS); err != nil {
		return used, err
	}
	ws, err := agent.NewWorkspace(absWS)
	if err != nil {
		return used, err
	}
	name := filepath.Base(absArtifact)
	if err := seed(t, ws, strings.TrimSuffix(absWS, wsSuffix), name, source); err != nil {
		return used, fmt.Errorf("arbiter: seed workspace: %w", err)
	}

	loop := &agent.Loop{
		LLM:      a.Client,
		Tools:    ws.Tools(),
		WorkDir:  ws.Root,
		MaxTurns: maxTurns,
		MaxWall:  wall,
		Log:      a.Logf,
		Hook:     agent.TranscriptHook(filepath.Join(ws.Root, "transcript.jsonl")),
	}
	sess := agent.NewSession(loop, systemPrompt(spec, name), taskPrompt(t, spec, name, string(source)))
	a.logf("[arbiter %s %d] reviewing %s, model %s", spec.Kind, t.ID, name, a.Client.Model())

	ev, err := sess.Step(ctx)
	used = sess.Usage()
	if ctx.Err() != nil {
		return used, ctx.Err()
	}
	if err != nil {
		a.logf("[arbiter %s %d] session failed (%v), accepting", spec.Kind, t.ID, err)
		return used, nil
	}
	if !ev.Finished {
		a.logf("[arbiter %s %d] reviewer did not finish after %d turns (%s), accepting", spec.Kind, t.ID, ev.Turns, ev.Err)
		return used, nil
	}
	v, err := readVerdict(ws)
	if err != nil {
		a.logf("[arbiter %s %d] %v, accepting", spec.Kind, t.ID, err)
		return used, nil
	}
	switch v.Verdict {
	case "accept":
		a.logf("[arbiter %s %d] accept after %d turns: %s", spec.Kind, t.ID, ev.Turns, ev.Notes)
		return used, nil
	case "reject":
	default:
		a.logf("[arbiter %s %d] verdict %q is neither accept nor reject, accepting", spec.Kind, t.ID, v.Verdict)
		return used, nil
	}
	input, ok := a.confirm(ctx, t, spec, ws, absArtifact, v)
	if ctx.Err() != nil {
		return used, ctx.Err()
	}
	if !ok {
		return used, nil
	}
	a.logf("[arbiter %s %d] reject after %d turns: %s", spec.Kind, t.ID, ev.Turns, v.Case)
	return used, &synth.CaseError{
		Case:   "arbiter: " + strings.TrimSpace(v.Case),
		Want:   strings.TrimSpace(v.Want),
		Got:    strings.TrimSpace(v.Got),
		Target: clip(input, targetClip),
	}
}

// seed fills the reviewer's workspace with what the writer saw, copied from
// the writer's workspace when it exists, plus the artifact under its own name.
// The writer's transcript is deliberately not copied: the reviewer must judge
// the program, not the writer's reasoning about it. When the writer's
// workspace is absent, the statement and samples come from the task.
func seed(t model.Task, ws *agent.Workspace, writerDir, artifactName string, source []byte) error {
	for _, f := range []string{"statement.md", "harness.py", "failing.in", "io.hpp", "main.cpp", "validator.cpp", "generator.cpp", "build.sh", "correct.py", "correct.cpp", "correct.sh"} {
		if err := copyFile(filepath.Join(writerDir, f), filepath.Join(ws.Root, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, d := range []string{"samples", "refs", "reject", "vendor"} {
		if err := copyDir(filepath.Join(writerDir, d), filepath.Join(ws.Root, d)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(ws.Root, "statement.md")); err != nil {
		if err := os.WriteFile(filepath.Join(ws.Root, "statement.md"), []byte(t.Statement), 0o644); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(ws.Root, "samples")); err != nil {
		for i, sm := range t.Samples {
			in := filepath.Join(ws.Root, "samples", strconv.Itoa(i+1)+".in")
			if err := os.MkdirAll(filepath.Dir(in), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(in, []byte(withNewline(sm.Input)), 0o644); err != nil {
				return err
			}
			out := filepath.Join(ws.Root, "samples", strconv.Itoa(i+1)+".out")
			if err := os.WriteFile(out, []byte(withNewline(sm.Output)), 0o644); err != nil {
				return err
			}
		}
	}
	dst, err := ws.Resolve(artifactName)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, source, 0o644)
}

func copyFile(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if strings.HasSuffix(src, ".sh") {
		mode = 0o755
	}
	return os.WriteFile(dst, raw, mode)
}

// copyDir copies the regular files below src, keeping the layout.
func copyDir(src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return copyFile(path, filepath.Join(dst, rel))
	})
}

// readVerdict parses verdict.json from the workspace.
func readVerdict(ws *agent.Workspace) (verdict, error) {
	var v verdict
	raw, err := os.ReadFile(filepath.Join(ws.Root, verdictFile))
	if err != nil {
		return v, fmt.Errorf("%s missing: %w", verdictFile, err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("%s malformed: %v", verdictFile, err)
	}
	v.Verdict = strings.ToLower(strings.TrimSpace(v.Verdict))
	return v, nil
}

// confirm re-runs the artifact on the files the reviewer named and reports
// whether the rejection stands. It returns the input's content for the
// feedback.
//
// Only the exit code is confirmed, and only when the reviewer states one.
// A rejection has two halves: what the statement demands (want) and what the
// artifact did (got). The first half is a reading of the statement that no
// mechanical step can check without a second oracle; the writer receives it
// as feedback and the floor still decides the next attempt, so a wrong reading
// costs one round, not the artifact. The second half is a fact about the
// program, and the failure mode worth guarding against is a reviewer that
// never ran the program, misread its output, or ran an edited copy: an exit
// code that does not reproduce catches all three. Stdout wording, timing and
// everything else in got are not part of any contract here, so they are not
// compared. A claim without an exit code is taken at its word.
func (a *LLM) confirm(ctx context.Context, t model.Task, spec synth.Spec, ws *agent.Workspace, artifact string, v verdict) (string, bool) {
	inPath, err := ws.Resolve(v.Files.Input)
	if err != nil {
		a.logf("[arbiter %s %d] rejection names no usable input file (%v), accepting", spec.Kind, t.ID, err)
		return "", false
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		a.logf("[arbiter %s %d] rejection names a missing input file (%v), accepting", spec.Kind, t.ID, err)
		return "", false
	}
	input := string(raw)
	args := []string{artifact, inPath}
	if v.Files.Ref != "" || v.Files.Target != "" {
		for _, f := range []string{v.Files.Ref, v.Files.Target} {
			p, err := ws.Resolve(f)
			if err == nil {
				_, err = os.Stat(p)
			}
			if err != nil {
				a.logf("[arbiter %s %d] rejection names a missing file (%v), accepting", spec.Kind, t.ID, err)
				return input, false
			}
			args = append(args, p)
		}
	}

	claimed, ok := exitCodeIn(v.Got)
	if !ok {
		a.logf("[arbiter %s %d] rejection states no exit code, taking it at its word", spec.Kind, t.ID)
		return input, true
	}
	if wantCode, ok := exitCodeIn(v.Want); ok && wantCode == claimed {
		a.logf("[arbiter %s %d] rejection wants and got the same exit %d, accepting", spec.Kind, t.ID, claimed)
		return input, false
	}

	// Run the original artifact, never the copy in the reviewer's workspace.
	// C++ specs are rebuilt from that original with embedded harness sources,
	// not with anything the reviewer could edit.
	binary := filepath.Join(ws.Root, "original-spec.bin")
	if spec.Kind == "spec" {
		if err := specbuild.Compile(ctx, artifact, binary); err != nil {
			a.logf("[arbiter spec %d] original C++ artifact no longer compiles (%v), accepting", t.ID, err)
			return input, false
		}
	}
	cctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if spec.Kind == "spec" {
		cmd = exec.CommandContext(cctx, binary, "validate", inPath)
	} else {
		cmd = exec.CommandContext(cctx, runner.PythonPath(), runner.PythonArgs(args[0], args[1:]...)...)
	}
	agent.IsolateProcess(cmd)
	cmd.Dir = ws.Root
	cmd.Env = append(os.Environ(), runner.PythonEnv()...)
	var out limited
	out.limit = 16 << 10
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return input, false
	}
	if cctx.Err() == context.DeadlineExceeded {
		a.logf("[arbiter %s %d] artifact timed out on %s where the reviewer claims exit %d, accepting", spec.Kind, t.ID, v.Case, claimed)
		return input, false
	}
	if cmd.ProcessState == nil {
		a.logf("[arbiter %s %d] artifact did not start (%v), accepting", spec.Kind, t.ID, runErr)
		return input, false
	}
	if observed := cmd.ProcessState.ExitCode(); observed != claimed {
		a.logf("[arbiter %s %d] reviewer claims exit %d on %s, artifact exits %d (%s), accepting",
			spec.Kind, t.ID, claimed, v.Case, observed, firstLine(out.String()))
		return input, false
	}
	return input, true
}

// exitRe finds the first integer after the word "exit" in a claim such as
// "exit 1 (not a permutation)" or "exited with code 0".
var exitRe = regexp.MustCompile(`(?i)exit[^0-9]{0,20}(\d+)`)

func exitCodeIn(s string) (int, bool) {
	m := exitRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

func (a *LLM) logf(format string, args ...any) {
	if a.Logf != nil {
		a.Logf(format, args...)
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n[... %d more bytes ...]", len(s)-n)
}

func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			return clip(ln, 200)
		}
	}
	return "no output"
}

func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

type limited struct {
	buf   strings.Builder
	limit int
}

func (l *limited) Write(p []byte) (int, error) {
	room := l.limit - l.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		l.buf.Write(p[:room])
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

func (l *limited) String() string { return l.buf.String() }
