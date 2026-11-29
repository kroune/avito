package spec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/runner"
)

// HarnessSources contains the IO interface, both implementations, the CLI and
// versioned dependencies. Embedding them makes judged runs independent of the
// source checkout and of network access.
//
//go:embed cpp
var harnessSources embed.FS

var CompileTimeout = 90 * time.Second

var sharedHarness struct {
	mu       sync.Mutex
	building bool
	done     chan struct{}
	dir      string
	objects  []string
}

// harnessBuilder is replaceable only by package tests. Production caches a
// successful cold build, never a transient compiler/cancellation failure.
var harnessBuilder = compileHarnessCommand

var supportNames = []string{
	"io.hpp", "main.cpp", "validator.cpp", "generator.cpp", "build.sh",
	"vendor/testlib.h", "vendor/jngen.h", "vendor/jngen.LICENSE", "vendor/VERSIONS.md",
}

// CompileError means the task-authored spec.cpp is not a valid C++17
// spec(IO&) translation unit. Its diagnostics are concrete writer feedback.
type CompileError struct {
	Diagnostics string
}

func (e *CompileError) Error() string { return "C++17 spec compilation failed: " + e.Diagnostics }

// MaterializeSupport writes the exact embedded harness next to a spec source,
// allowing the writer and arbiter to run ./build.sh spec.cpp spec.bin locally.
func MaterializeSupport(dir string) error {
	for _, name := range supportNames {
		raw, err := fs.ReadFile(harnessSources, "cpp/"+name)
		if err != nil {
			return fmt.Errorf("embedded spec support %s: %w", name, err)
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if name == "build.sh" {
			mode = 0o755
		}
		if err := os.WriteFile(path, raw, mode); err != nil {
			return err
		}
	}
	return nil
}

// Compile links one task source against ValidatorIO (testlib) and GeneratorIO
// (jngen). The output is a standalone executable used by both production paths.
func Compile(ctx context.Context, sourcePath, outputPath string) error {
	absSource, err := filepath.Abs(sourcePath)
	if err != nil {
		return err
	}
	absOutput, err := filepath.Abs(outputPath)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(runner.CXX()); err != nil {
		return fmt.Errorf("spec: C++17 compiler g++ not found: %w", err)
	}
	dir, objects, err := compileHarnessObjects(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOutput), 0o755); err != nil {
		return err
	}

	cctx, cancel := context.WithTimeout(ctx, CompileTimeout)
	defer cancel()
	args := []string{"-std=c++17", "-O2", "-pipe", "-w", "-Wno-psabi", "-I", dir, absSource}
	args = append(args, objects...)
	args = append(args, "-o", absOutput)
	cmd := exec.CommandContext(cctx, runner.CXX(), args...)
	agent.IsolateProcess(cmd)
	cmd.Dir = dir
	var diagnostics cappedBuffer
	diagnostics.limit = 32 << 10
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	runErr := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return &CompileError{Diagnostics: fmt.Sprintf("C++17 spec compilation timed out after %s", CompileTimeout)}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if runErr != nil {
		text := strings.TrimSpace(diagnostics.String())
		if text == "" {
			text = runErr.Error()
		}
		if len(text) > 12000 {
			text = text[:12000] + "\n[... diagnostics clipped ...]"
		}
		return &CompileError{Diagnostics: text}
	}
	if st, err := os.Stat(absOutput); err != nil || st.Size() == 0 {
		return fmt.Errorf("spec compiler produced no executable: %v", err)
	}
	return nil
}

// compileHarnessObjects compiles the versioned, task-independent translation
// units once per Go process. Callers coordinate without holding a mutex during
// compilation: cancellation always propagates, waiters may cancel, and a
// failed attempt is immediately retryable. Only successful objects are cached.
func compileHarnessObjects(ctx context.Context) (string, []string, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	for {
		sharedHarness.mu.Lock()
		if len(sharedHarness.objects) > 0 {
			dir, objects := sharedHarness.dir, sharedHarness.objects
			sharedHarness.mu.Unlock()
			return dir, objects, nil
		}
		if sharedHarness.building {
			done := sharedHarness.done
			sharedHarness.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return "", nil, ctx.Err()
			}
		}
		sharedHarness.building = true
		sharedHarness.done = make(chan struct{})
		done := sharedHarness.done
		sharedHarness.mu.Unlock()

		dir, objects, err := harnessBuilder(ctx)

		sharedHarness.mu.Lock()
		if err == nil {
			sharedHarness.dir = dir
			sharedHarness.objects = objects
		}
		sharedHarness.building = false
		close(done)
		sharedHarness.mu.Unlock()
		if err != nil {
			if dir != "" {
				_ = os.RemoveAll(dir)
			}
			return "", nil, err
		}
		return dir, objects, nil
	}
}

func compileHarnessCommand(ctx context.Context) (string, []string, error) {
	dir, err := os.MkdirTemp("", "spec-harness-objects-")
	if err != nil {
		return "", nil, err
	}
	if err := MaterializeSupport(dir); err != nil {
		return dir, nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, CompileTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, runner.CXX(), "-std=c++17", "-O2", "-pipe", "-w", "-Wno-psabi", "-I", dir,
		"-c", filepath.Join(dir, "main.cpp"), filepath.Join(dir, "validator.cpp"), filepath.Join(dir, "generator.cpp"))
	agent.IsolateProcess(cmd)
	cmd.Dir = dir
	var diagnostics cappedBuffer
	diagnostics.limit = 32 << 10
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	if err := cmd.Run(); err != nil {
		return dir, nil, fmt.Errorf("compile embedded C++ spec harness: %w: %s", err, diagnostics.String())
	}
	if cctx.Err() != nil {
		return dir, nil, cctx.Err()
	}
	return dir, []string{filepath.Join(dir, "main.o"), filepath.Join(dir, "validator.o"), filepath.Join(dir, "generator.o")}, nil
}

// BuildScript is the writer-facing equivalent of Compile.
func BuildScript() string {
	raw, err := fs.ReadFile(harnessSources, "cpp/build.sh")
	if err != nil {
		panic(errors.New("embedded cpp/build.sh missing"))
	}
	return string(bytes.Clone(raw))
}

// HarnessHash identifies the embedded C++ harness. A cached spec executable
// is only coherent with the harness it was linked against, so the version
// of an installed spec folds this in: a generator or validator change then
// re-installs every spec instead of silently running stale binaries.
func HarnessHash() string {
	h := sha256.New()
	for _, name := range supportNames {
		raw, err := fs.ReadFile(harnessSources, "cpp/"+name)
		if err != nil {
			continue
		}
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}
