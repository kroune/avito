package spec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"hackagent/internal/agent"
	"hackagent/internal/model"
	"hackagent/internal/verify"
)

func TestPlusStringTokenRoundTrips(t *testing.T) {
	binary := compileBody(t, plusSpec)
	raw, err := Generate(context.Background(), binary, 0, "random")
	if err != nil || string(raw) != "+\n" {
		t.Fatalf("declared plus token generation = %q, %v", raw, err)
	}
	if _, _, err := verify.Normalize(raw); err != nil {
		t.Fatalf("generic byte normalization must not reject a string plus: %v", err)
	}
	input := filepath.Join(t.TempDir(), "plus.in")
	if err := os.WriteFile(input, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	ok, reason, err := Validate(context.Background(), binary, input)
	if err != nil || !ok {
		t.Fatalf("the same spec must accept its declared '+' token: ok=%v reason=%q err=%v", ok, reason, err)
	}
}

func TestWideInt64GenerationUnderUBSan(t *testing.T) {
	requireCXX(t)
	dir := t.TempDir()
	source := writeSource(t, dir, wideSpec)
	if err := MaterializeSupport(dir); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "wide-ubsan")
	ctx, cancel := context.WithTimeout(context.Background(), CompileTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "g++", "-std=c++17", "-O1", "-g",
		"-fsanitize=undefined", "-fno-sanitize-recover=all", "-I", dir,
		filepath.Join(dir, "main.cpp"), filepath.Join(dir, "validator.cpp"),
		filepath.Join(dir, "generator.cpp"), source, "-o", binary)
	cmd.Dir = dir
	agent.IsolateProcess(cmd)
	var diagnostics cappedBuffer
	diagnostics.limit = 32 << 10
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	if err := cmd.Run(); err != nil {
		t.Fatalf("UBSan build: %v\n%s", err, diagnostics.String())
	}

	for _, profile := range []string{"tiny", "small", "random"} {
		for seed := 0; seed < 24; seed++ {
			raw, err := Generate(context.Background(), binary, seed, profile)
			if err != nil {
				t.Fatalf("%s seed %d: %v", profile, seed, err)
			}
			value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			if err != nil {
				t.Fatalf("%s seed %d generated %q: %v", profile, seed, raw, err)
			}
			switch profile {
			case "tiny":
				if value > 0 {
					t.Fatalf("LLONG_MIN..0 generated %d", value)
				}
			case "small":
				if value < 0 {
					t.Fatalf("0..LLONG_MAX generated %d", value)
				}
			}
		}
	}
	// Distinct full-64-bit seeds must not collapse to the same jngen state.
	a, err := Generate(context.Background(), binary, 0, "random")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate(context.Background(), binary, 4294967297, "random")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) {
		t.Fatalf("seeds 0 and 4294967297 collided: %q", a)
	}
}

func TestRandomSmallSizeCoversRangeDeterministically(t *testing.T) {
	binary := compileBody(t, randomSizeSpec)
	seen := map[int]bool{}
	for seed := 0; seed < 40; seed++ {
		raw, err := Generate(context.Background(), binary, seed, "random")
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || n < 1 || n > 3 {
			t.Fatalf("seed %d generated %q: %v", seed, raw, err)
		}
		seen[n] = true
		if seed == 7 {
			again, err := Generate(context.Background(), binary, seed, "random")
			if err != nil || !bytes.Equal(raw, again) {
				t.Fatalf("seed %d is not deterministic: %q vs %q (%v)", seed, raw, again, err)
			}
		}
	}
	for n := 1; n <= 3; n++ {
		if !seen[n] {
			t.Fatalf("random size never generated %d; coverage %v", n, seen)
		}
	}
}

func TestSeedCLIIsStrictDecimal(t *testing.T) {
	binary := compileBody(t, plusSpec)
	for _, seed := range []string{"", " ", " 1", "1 ", "+1", "-1", "1x", "1.0", "18446744073709551616"} {
		cmd := exec.Command(binary, "gen", seed, "random")
		out, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState.ExitCode() != 2 {
			t.Fatalf("seed %q must exit 2, got code=%d err=%v output=%q", seed, cmd.ProcessState.ExitCode(), err, out)
		}
	}
	for _, seed := range []string{"0", "0001", "18446744073709551615"} {
		cmd := exec.Command(binary, "gen", seed, "random")
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != "+\n" {
			t.Fatalf("valid seed %q: code=%d err=%v output=%q", seed, cmd.ProcessState.ExitCode(), err, out)
		}
	}
}

func resetHarnessBuildForTest() {
	sharedHarness.mu.Lock()
	sharedHarness.building = false
	sharedHarness.done = nil
	sharedHarness.dir = ""
	sharedHarness.objects = nil
	sharedHarness.mu.Unlock()
}

func TestColdHarnessBuildHonorsCancellation(t *testing.T) {
	resetHarnessBuildForTest()
	oldBuilder := harnessBuilder
	t.Cleanup(func() {
		harnessBuilder = oldBuilder
		resetHarnessBuildForTest()
	})
	entered := make(chan struct{})
	harnessBuilder = func(ctx context.Context) (string, []string, error) {
		close(entered)
		<-ctx.Done()
		return "", nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := compileHarnessObjects(ctx)
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cold build ignored caller cancellation: %v", err)
	}
}

func TestColdHarnessFailureIsRetryableAndSuccessIsCached(t *testing.T) {
	resetHarnessBuildForTest()
	oldBuilder := harnessBuilder
	t.Cleanup(func() {
		harnessBuilder = oldBuilder
		resetHarnessBuildForTest()
	})
	calls := 0
	goodDir := t.TempDir()
	harnessBuilder = func(context.Context) (string, []string, error) {
		calls++
		if calls == 1 {
			return filepath.Join(goodDir, "transient"), nil, errors.New("transient compiler failure")
		}
		return goodDir, []string{filepath.Join(goodDir, "main.o")}, nil
	}
	if _, _, err := compileHarnessObjects(context.Background()); err == nil || !strings.Contains(err.Error(), "transient") {
		t.Fatalf("first failure = %v", err)
	}
	dir, objects, err := compileHarnessObjects(context.Background())
	if err != nil || dir != goodDir || len(objects) != 1 {
		t.Fatalf("retry after transient failure: %q %v %v", dir, objects, err)
	}
	if _, _, err := compileHarnessObjects(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("successful build was not cached, builder calls=%d", calls)
	}
}

func TestFloorRejectsNondeterministicSeed(t *testing.T) {
	body := `#include "io.hpp"
#include <chrono>
void spec(IO& io) {
    if (io.is_gen()) {
        io.write_integer(std::chrono::steady_clock::now().time_since_epoch().count());
    } else {
        io.integer(1, 9223372036854775807LL);
    }
    io.eoln();
    io.eof();
}
`
	source := writeSource(t, t.TempDir(), body)
	binary := source + ".bin"
	if err := Compile(context.Background(), source, binary); err != nil {
		t.Fatal(err)
	}
	task := fiveTask()
	task.Samples = []model.Sample{{Input: "1\n", Output: "1\n"}}
	s := &Synth{Runner: &fakeRunner{}, Dir: t.TempDir()}
	ce := caseOf(t, s.floor(context.Background(), task, &state{}, binary))
	if !strings.Contains(ce.Case, "/ determinism") {
		t.Fatalf("floor did not prove determinism: %+v", ce)
	}
}

func TestVersionedInstallReadersNeverSeeMixedPairs(t *testing.T) {
	s := &Synth{Dir: t.TempDir()}
	sourceV1 := writeSource(t, t.TempDir(), GoodSpec)
	sourceV2 := writeSource(t, t.TempDir(), GoodSpec+"\n// second immutable generation\n")
	if _, err := s.Install(context.Background(), fiveTask(), sourceV1); err != nil {
		t.Fatal(err)
	}
	selected := s.Cached(fiveTask())
	if selected == "" || SourceForBinary(selected) == "" {
		t.Fatal("initial version was not selected coherently")
	}

	stop := make(chan struct{})
	errCh := make(chan error, 4)
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				binary := s.Cached(fiveTask())
				if binary == "" {
					errCh <- errors.New("reader saw an empty generation during installation")
					return
				}
				source := SourceForBinary(binary)
				if filepath.Dir(source) != filepath.Dir(binary) {
					errCh <- fmt.Errorf("mixed paths: %s vs %s", source, binary)
					return
				}
				raw, err := os.ReadFile(source)
				if err != nil {
					errCh <- err
					return
				}
				version := filepath.Base(filepath.Dir(binary))
				want := fmt.Sprintf("%x-%s", sha256.Sum256(raw), HarnessHash())
				if version != want || !strings.Contains(filepath.Base(binary), want) {
					errCh <- fmt.Errorf("mixed source hash %s with binary version %s", want, version)
					return
				}
			}
		}()
	}
	for i := 0; i < 6; i++ {
		source := sourceV1
		if i%2 == 1 {
			source = sourceV2
		}
		if _, err := s.Install(context.Background(), fiveTask(), source); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}
