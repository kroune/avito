// Package fetch downloads everything the contest cabinet publishes for the
// problems of the online stage and stores it in a fixed on-disk layout.
//
// The cabinet is a server-rendered web UI: statements are HTML and solutions are
// raw files under /materials/<n>. There is also a JSON API on another host, but
// it is unreachable from the build machine, so this package scrapes the UI with
// the participant session cookie.
//
// Layout under Options.Dir:
//
//	tasks/<id>/statement.md
//	tasks/<id>/samples.json
//	tasks/<id>/correct.<ext>
//	tasks/<id>/wrong-1.<ext> ... wrong-5.<ext>
//	tasks/manifest.json
package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hackagent/internal/model"
)

// DefaultBaseURL is the participants' cabinet.
const DefaultBaseURL = "https://hack-contest.kroune.tech"

const (
	// maxConcurrent is the politeness budget: two requests in flight at once.
	maxConcurrent = 2
	// maxAttempts is the total number of tries for one URL.
	maxAttempts = 3
	// retryBase is the first backoff delay; it doubles per attempt.
	retryBase = 400 * time.Millisecond
	// maxBody caps a single response, comfortably above any statement or
	// solution this contest publishes.
	maxBody = 16 << 20
	// defaultTimeout bounds a whole request when no client is supplied.
	defaultTimeout = 60 * time.Second
)

// Options configures a fetch run.
type Options struct {
	BaseURL string       // default https://hack-contest.kroune.tech
	Cookie  string       // hc_session value; defaults to os.Getenv("HACK_COOKIE")
	Dir     string       // root of the data directory, e.g. "data"
	Client  *http.Client // optional
}

// All fetches problems 1..10, writes every file and the manifest, and returns
// the tasks ordered by id.
func All(ctx context.Context, o Options) ([]model.Task, error) {
	f, err := newFetcher(o)
	if err != nil {
		return nil, err
	}
	ids, err := f.taskIDs(ctx)
	if err != nil {
		return nil, err
	}

	tasks := make([]model.Task, len(ids))
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for w := 0; w < maxConcurrent && w < len(ids); w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := worker; i < len(ids); i += maxConcurrent {
				if err := ctx.Err(); err != nil {
					errs[i] = err
					continue
				}
				t, err := f.load(ctx, ids[i])
				if err != nil {
					errs[i] = fmt.Errorf("problem %d: %w", ids[i], err)
					continue
				}
				tasks[i] = t
			}
		}(w)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if err := f.saveManifest(tasks); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	return tasks, nil
}

// One fetches a single problem, writes its files and merges it into the
// manifest. The returned paths are absolute.
func One(ctx context.Context, o Options, id int) (model.Task, error) {
	if id <= 0 {
		return model.Task{}, fmt.Errorf("problem %d: invalid id", id)
	}
	f, err := newFetcher(o)
	if err != nil {
		return model.Task{}, err
	}
	t, err := f.load(ctx, id)
	if err != nil {
		return model.Task{}, fmt.Errorf("problem %d: %w", id, err)
	}
	if err := f.upsertManifest(t); err != nil {
		return model.Task{}, fmt.Errorf("problem %d: manifest: %w", id, err)
	}
	return t, nil
}

// fetcher is the shared HTTP plumbing of one run.
type fetcher struct {
	base    string
	cookie  string
	client  *http.Client
	sem     chan struct{}
	dataDir string
}

func newFetcher(o Options) (*fetcher, error) {
	base := strings.TrimRight(strings.TrimSpace(o.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	cookie, err := sessionCookie(o.Cookie)
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSpace(o.Dir)
	if dir == "" {
		dir = "data"
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("data dir %q: %w", dir, err)
	}
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	return &fetcher{
		base:    base,
		cookie:  cookie,
		client:  client,
		sem:     make(chan struct{}, maxConcurrent),
		dataDir: abs,
	}, nil
}

// sessionCookie resolves the cookie value and validates it before any request
// is sent, so a misconfiguration fails with one clear message.
func sessionCookie(given string) (string, error) {
	value := strings.TrimSpace(given)
	if value == "" {
		value = strings.TrimSpace(os.Getenv("HACK_COOKIE"))
	}
	if value == "" {
		return "", fmt.Errorf("no session cookie: set HACK_COOKIE (hc_session value)")
	}
	if !strings.Contains(value, "hc_session=") {
		value = "hc_session=" + strings.TrimSuffix(value, ";")
	}
	return value, nil
}

// taskIDs discovers the published problems from the index page and falls back
// to the documented 1..10 when the index cannot be used.
func (f *fetcher) taskIDs(ctx context.Context) ([]int, error) {
	body, err := f.get(ctx, "/tasks")
	if err != nil {
		return fallbackIDs(), nil
	}
	seen := map[int]bool{}
	doc := string(body)
	for i := 0; ; {
		rel := strings.Index(doc[i:], `href="/tasks/`)
		if rel < 0 {
			break
		}
		p := i + rel + len(`href="/tasks/`)
		j := p
		for j < len(doc) && doc[j] >= '0' && doc[j] <= '9' {
			j++
		}
		if j > p {
			if n, err := strconv.Atoi(doc[p:j]); err == nil && n > 0 {
				seen[n] = true
			}
		}
		i = j
	}
	if len(seen) == 0 {
		return fallbackIDs(), nil
	}
	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids, nil
}

func fallbackIDs() []int {
	ids := make([]int, 10)
	for i := range ids {
		ids[i] = i + 1
	}
	return ids
}

// get performs one logical GET with bounded retries on 429 and 5xx.
func (f *fetcher) get(ctx context.Context, path string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := retryBase << uint(attempt-1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		body, retry, err := f.do(ctx, path)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
	}
	return nil, fmt.Errorf("after %d attempts: %w", maxAttempts, lastErr)
}

// do issues one request. The second result says whether the failure is worth
// retrying.
func (f *fetcher) do(ctx context.Context, path string) (body []byte, retry bool, err error) {
	select {
	case f.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-f.sem }()

	url := f.base + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, fmt.Errorf("request %s: %w", path, err)
	}
	req.Header.Set("Cookie", f.cookie)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*")
	resp, err := f.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, true, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			return nil, true, fmt.Errorf("GET %s: read body: %w", path, err)
		}
		return raw, false, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, false, fmt.Errorf("GET %s: %s: session cookie rejected, check HACK_COOKIE", path, resp.Status)
	case resp.StatusCode == http.StatusNotFound:
		return nil, false, fmt.Errorf("GET %s: 404 not found", path)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, true, fmt.Errorf("GET %s: %s", path, resp.Status)
	default:
		return nil, false, fmt.Errorf("GET %s: %s", path, resp.Status)
	}
}

// load fetches and stores one problem.
func (f *fetcher) load(ctx context.Context, id int) (model.Task, error) {
	raw, err := f.get(ctx, "/tasks/"+strconv.Itoa(id))
	if err != nil {
		return model.Task{}, err
	}
	page, err := parseProblem(string(raw))
	if err != nil {
		return model.Task{}, fmt.Errorf("parse: %w", err)
	}

	task := model.Task{
		ID:         id,
		Title:      page.Title,
		Limits:     page.Limits,
		Samples:    page.Samples,
		AnswerMode: detectAnswerMode(page.Desc, page.Input, page.Output, page.Notes),
	}
	task.Limits.MaxInputB = page.MaxInputB

	taskDir := filepath.Join(f.dataDir, "tasks", strconv.Itoa(id))
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return model.Task{}, fmt.Errorf("create %s: %w", taskDir, err)
	}

	links := append([]materialLink{page.Correct}, page.Wrong...)
	names := make([]string, len(links))
	names[0] = strconv.Itoa(id) + "-correct"
	for i := 1; i < len(links); i++ {
		names[i] = strconv.Itoa(id) + "-" + strconv.Itoa(i)
	}
	sols, err := f.fetchSolutions(ctx, taskDir, names, links)
	if err != nil {
		return model.Task{}, err
	}
	task.Correct = sols[0]
	task.Wrong = sols[1:]

	task.Statement = renderStatement(task, page)
	if err := os.WriteFile(filepath.Join(taskDir, "statement.md"), []byte(task.Statement), 0o644); err != nil {
		return model.Task{}, fmt.Errorf("write statement: %w", err)
	}
	if err := writeSamples(filepath.Join(taskDir, "samples.json"), task.Samples); err != nil {
		return model.Task{}, err
	}
	return task, nil
}

// fetchSolutions downloads the materials two at a time, in order, and writes
// each one to its final file.
func (f *fetcher) fetchSolutions(ctx context.Context, taskDir string, names []string, links []materialLink) ([]model.Solution, error) {
	sols := make([]model.Solution, len(links))
	errs := make([]error, len(links))
	var wg sync.WaitGroup
	for w := 0; w < maxConcurrent && w < len(links); w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := worker; i < len(links); i += maxConcurrent {
				if err := ctx.Err(); err != nil {
					errs[i] = err
					continue
				}
				raw, err := f.get(ctx, links[i].Path)
				if err != nil {
					errs[i] = fmt.Errorf("solution %s: %w", links[i].File, err)
					continue
				}
				lang := detectLang(links[i].File, string(raw))
				path := filepath.Join(taskDir, fileName(names[i], lang))
				if err := os.WriteFile(path, raw, 0o644); err != nil {
					errs[i] = fmt.Errorf("write %s: %w", path, err)
					continue
				}
				sols[i] = model.Solution{Name: names[i], Lang: lang, Path: path, Source: string(raw)}
			}
		}(w)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return sols, nil
}

// fileName maps "1-correct" to "correct.py" and "1-3" to "wrong-3.py".
func fileName(name, lang string) string {
	short := name
	if i := strings.IndexByte(name, '-'); i >= 0 {
		short = name[i+1:]
	}
	if short == "correct" {
		return "correct" + extForLang(lang)
	}
	return "wrong-" + short + extForLang(lang)
}
