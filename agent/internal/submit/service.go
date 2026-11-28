// Package submit implements the contest countertest upload and polling loop.
// A caller normally constructs one Service and calls Tick once every 30
// seconds. State is safe to resume after a restart and is keyed by both pair
// and SHA-256 of the input bytes.
//
// On Unix, concurrent processes are serialized with flock(2) for each complete
// cycle. Other platforms reject the cycle rather than risk duplicate uploads.
package submit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Config configures a Service. Token is used in Authorization headers and in
// the reference idempotency-key derivation; it is never written to state.
type Config struct {
	Server   string
	Token    string
	InputDir string
	StateDir string

	// Client defaults to an http.Client with a 30-second timeout.
	Client *http.Client
	// AllowHTTP permits plaintext HTTP for local httptest servers. Production
	// configurations must leave it false and use an HTTPS Server URL.
	AllowHTTP bool
	// Now is optional and primarily useful for testing poll_after_ms handling.
	Now func() time.Time
}

// Service is safe to construct afresh for every run; all durable information
// is loaded from StateDir while holding its interprocess lock.
type Service struct {
	server    string
	token     string
	inputDir  string
	statePath string
	lockPath  string
	client    *http.Client
	now       func() time.Time
}

// Verdict describes final statuses for one exact pair/input combination. The
// server sometimes returns one status and sometimes an array; Statuses keeps
// every array element in its original order.
type Verdict struct {
	Pair         string
	InputSHA256  string
	SubmissionID string
	Statuses     []string
}

// Report contains only non-secret information suitable for CLI logging.
type Report struct {
	Submitted []string  // input filenames accepted in this cycle
	Polled    []string  // submission IDs polled successfully in this cycle
	Verdicts  []Verdict // results that became final in this cycle
	Pending   int       // accepted submissions still awaiting final results
}

// New validates configuration and prepares the input and state directories.
func New(config Config) (*Service, error) {
	server, err := validateServer(config.Server, config.AllowHTTP)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(config.Token)
	if token == "" {
		return nil, fmt.Errorf("submission token is required")
	}
	if strings.TrimSpace(config.InputDir) == "" {
		return nil, fmt.Errorf("input directory is required")
	}
	if strings.TrimSpace(config.StateDir) == "" {
		return nil, fmt.Errorf("state directory is required")
	}
	if err := os.MkdirAll(config.InputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create input directory: %w", err)
	}
	if err := os.MkdirAll(config.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	client := config.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		server: server, token: token,
		inputDir:  config.InputDir,
		statePath: filepath.Join(config.StateDir, "state.json"),
		lockPath:  filepath.Join(config.StateDir, "state.lock"),
		client:    client, now: now,
	}, nil
}

// InputDir is the staging directory read on each submission cycle.
func (s *Service) InputDir() string { return s.inputDir }

// String avoids accidentally exposing configuration if a Service is logged.
func (s *Service) String() string { return "countertest submission service" }

// GoString avoids accidentally exposing configuration with %#v formatting.
func (s *Service) GoString() string { return s.String() }

// Tick polls due submissions, then submits every untried current input in
// deterministic size-bounded batches. The optional prepare callback runs after
// polling and before inputs are read, with the latest server state. It is where
// the CLI selects the next candidate for each pair.
// If an upload fails, later batches are left untouched so the retry selects
// exactly the same batch and reuses its deterministic idempotency key.
func (s *Service) Tick(ctx context.Context, prepare ...func(QueueState) error) (report Report, retErr error) {
	unlock, err := lockState(ctx, s.lockPath)
	if err != nil {
		return report, err
	}
	defer func() {
		retErr = errors.Join(retErr, unlock())
	}()

	state, err := loadState(s.statePath)
	if err != nil {
		return report, err
	}
	errs := s.pollOutstanding(ctx, state, &report)
	if err := ctx.Err(); err != nil {
		report.Pending = state.pending()
		return report, errors.Join(append(errs, err)...)
	}
	if len(prepare) > 1 {
		report.Pending = state.pending()
		return report, fmt.Errorf("Tick accepts at most one prepare callback")
	}
	if len(prepare) == 1 && prepare[0] != nil {
		if err := prepare[0](QueueState{state: state}); err != nil {
			report.Pending = state.pending()
			return report, errors.Join(append(errs, err)...)
		}
	}

	files, err := readInputs(s.inputDir)
	if err != nil {
		report.Pending = state.pending()
		return report, errors.Join(append(errs, err)...)
	}
	untried := make([]inputFile, 0, len(files))
	for _, file := range files {
		if state.hacked(file.pair) {
			continue
		}
		if _, tried := state.Entries[file.pair][file.sha256]; tried {
			continue
		}
		untried = append(untried, file)
	}
	batches, err := planBatches(untried)
	if err != nil {
		report.Pending = state.pending()
		return report, errors.Join(append(errs, err)...)
	}

	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		key := idempotencyKey(s.token, batch.files)
		response, err := s.post(ctx, batch.payload, batch.filename, key)
		if err != nil {
			errs = append(errs, fmt.Errorf("submit batch: %w", err))
			break
		}
		entries := make([]*entry, 0, len(batch.files))
		for _, file := range batch.files {
			e := &entry{
				Pair: file.pair, InputSHA256: file.sha256, Filename: file.name,
				SubmissionID: response.SubmissionID, State: response.State,
				IdempotencyKey: key,
			}
			entries = append(entries, e)
		}
		verdicts, err := applyResponse(entries, response, s.now())
		if err != nil {
			errs = append(errs, fmt.Errorf("submit batch: %w", err))
			break
		}
		for _, e := range entries {
			state.put(e)
		}
		if err := saveState(s.statePath, state); err != nil {
			errs = append(errs, err)
			break
		}
		for _, file := range batch.files {
			report.Submitted = append(report.Submitted, file.name)
		}
		report.Verdicts = append(report.Verdicts, verdicts...)
	}
	report.Pending = state.pending()
	return report, errors.Join(errs...)
}

func (s *Service) pollOutstanding(ctx context.Context, state *diskState, report *Report) []error {
	groups := map[string][]*entry{}
	for _, byHash := range state.Entries {
		for _, e := range byHash {
			if e.State != stateDone {
				groups[e.SubmissionID] = append(groups[e.SubmissionID], e)
			}
		}
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var errs []error
	nowMS := s.now().UnixMilli()
	for _, id := range ids {
		entries := groups[id]
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Pair != entries[j].Pair {
				return entries[i].Pair < entries[j].Pair
			}
			return entries[i].InputSHA256 < entries[j].InputSHA256
		})
		due := false
		for _, e := range entries {
			if e.NextPollUnixMS <= nowMS {
				due = true
				break
			}
		}
		if !due {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		response, err := s.get(ctx, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("poll submission %s: %w", id, err))
			continue
		}
		verdicts, err := applyResponse(entries, response, s.now())
		if err != nil {
			errs = append(errs, fmt.Errorf("poll submission %s: %w", id, err))
			continue
		}
		if err := saveState(s.statePath, state); err != nil {
			errs = append(errs, err)
			continue
		}
		report.Polled = append(report.Polled, id)
		report.Verdicts = append(report.Verdicts, verdicts...)
	}
	return errs
}

// applyResponse validates a whole batch before changing any entry, preventing
// a partial DONE response from losing track of individual input hashes.
func applyResponse(entries []*entry, response wireResponse, now time.Time) ([]Verdict, error) {
	if response.State == stateDone {
		for _, e := range entries {
			values, ok := response.Results[e.Pair]
			if !ok {
				return nil, fmt.Errorf("DONE response has no result for pair %s", e.Pair)
			}
			if err := validateVerdicts(values); err != nil {
				return nil, fmt.Errorf("invalid result for pair %s: %w", e.Pair, err)
			}
		}
	}

	var verdicts []Verdict
	for _, e := range entries {
		e.State = response.State
		e.NextPollUnixMS = 0
		if response.State == stateDone {
			values := append([]string(nil), response.Results[e.Pair]...)
			e.Verdicts = values
			verdicts = append(verdicts, Verdict{
				Pair: e.Pair, InputSHA256: e.InputSHA256,
				SubmissionID: e.SubmissionID, Statuses: values,
			})
		} else {
			delay := time.Duration(response.PollAfterMS) * time.Millisecond
			e.NextPollUnixMS = now.Add(delay).UnixMilli()
		}
	}
	return verdicts, nil
}
