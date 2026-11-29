package judge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Server exposes the judge over two shapes. The cabinet's UI shape: a
// multipart POST of one .in file or one ZIP to /submissions, a JSON record of
// a past submission at /submissions/{id}. And the contest's API shape that
// internal/submit speaks: a raw octet-stream POST with an X-Filename header to
// /api/v1/submissions answered asynchronously with {submission_id, state,
// poll_after_ms, results}. It exists so the whole loop — export, upload,
// verdict — can be rehearsed with no contest behind it.
type Server struct {
	Judge *Judge

	mu   sync.Mutex
	subs map[string][]Result
	api  map[string]*apiSubmission
	keys map[string]string // Idempotency-Key -> submission id
}

// apiSubmission is the asynchronous state of one /api/v1 submission.
type apiSubmission struct {
	done    bool
	results map[string][]string // pair -> verdict statuses
}

// Statuses of the /api/v1 protocol, byte for byte as the real service replies.
const (
	apiHacked      = "HACKED"
	apiNotHacked   = "NOT_HACKED"
	apiInvalidTest = "INVALID_TEST"
)

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /submissions", s.submit)
	mux.HandleFunc("GET /submissions/{id}", s.get)
	mux.HandleFunc("POST /api/v1/submissions", s.apiSubmit)
	mux.HandleFunc("GET /api/v1/submissions/{id}", s.apiGet)
	mux.HandleFunc("GET /api/v1/progress", s.apiProgress)
	return mux
}

// apiSubmit accepts one raw .in file or one ZIP exactly like the contest API:
// the body is the payload, X-Filename names it, judging happens in the
// background and the verdicts arrive through polling.
func (s *Server) apiSubmit(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	name := r.Header.Get("X-Filename")
	if name == "" {
		name = "input.in"
	}
	key := r.Header.Get("Idempotency-Key")

	s.mu.Lock()
	if s.api == nil {
		s.api = map[string]*apiSubmission{}
		s.keys = map[string]string{}
	}
	if key != "" {
		if id, ok := s.keys[key]; ok {
			sub := s.api[id]
			s.mu.Unlock()
			s.apiReply(w, id, sub)
			return
		}
	}
	id := newID()
	sub := &apiSubmission{}
	s.api[id] = sub
	if key != "" {
		s.keys[key] = id
	}
	s.mu.Unlock()

	go s.judgeAPI(id, name, raw)
	s.apiReply(w, id, sub)
}

// judgeAPI runs the actual judgement after the POST already returned, which is
// what makes the client's poll loop meaningful.
func (s *Server) judgeAPI(id, name string, raw []byte) {
	ctx := context.Background()
	var results []Result
	if strings.HasSuffix(strings.ToLower(name), ".zip") {
		rs, err := s.Judge.Zip(ctx, raw)
		if err != nil {
			rs = []Result{{Name: name, Verdict: VerdictInvalid, Detail: "bad zip: " + err.Error()}}
		}
		results = rs
	} else {
		results = []Result{s.Judge.File(ctx, name, raw)}
	}
	byPair := map[string][]string{}
	for _, r := range results {
		pair := r.Pair
		if pair == "" {
			pair = strings.TrimSuffix(r.Name, ".in")
		}
		byPair[pair] = append(byPair[pair], apiStatus(r.Verdict))
	}
	s.mu.Lock()
	if s.subs == nil {
		s.subs = map[string][]Result{}
	}
	s.subs[id] = results
	if sub, ok := s.api[id]; ok {
		sub.results = byPair
		sub.done = true
	}
	s.mu.Unlock()
}

func (s *Server) apiGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	sub, ok := s.api[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.apiReply(w, r.PathValue("id"), sub)
}

// apiReply renders the submission in the wire shape internal/submit decodes.
func (s *Server) apiReply(w http.ResponseWriter, id string, sub *apiSubmission) {
	s.mu.Lock()
	done, results := sub.done, sub.results
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !done {
		json.NewEncoder(w).Encode(map[string]any{
			"submission_id": id, "state": "RUNNING", "poll_after_ms": 1500,
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{
		"submission_id": id, "state": "DONE", "poll_after_ms": 0, "results": results,
	})
}

// apiProgress is the team-wide view: every pair's verdict history across all
// submissions, HACKED pairs collapsed to the single string the real service
// uses, plus the ids still running.
func (s *Server) apiProgress(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	results := map[string]any{}
	pending := []string{}
	for id, sub := range s.api {
		if !sub.done {
			pending = append(pending, id)
			continue
		}
		for pair, statuses := range sub.results {
			if cur, ok := results[pair].(string); ok && cur == apiHacked {
				continue
			}
			hacked := false
			for _, st := range statuses {
				if st == apiHacked {
					hacked = true
				}
			}
			if hacked {
				results[pair] = apiHacked
				continue
			}
			prev, _ := results[pair].([]string)
			results[pair] = append(prev, statuses...)
		}
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"pending_submissions": pending, "results": results})
}

// apiStatus maps a cabinet verdict onto the API's three statuses.
func apiStatus(verdict string) string {
	switch verdict {
	case VerdictHack, VerdictHackTL:
		return apiHacked
	case VerdictNoHack:
		return apiNotHacked
	default:
		return apiInvalidTest
	}
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(96 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	file, hdr, err := r.FormFile("archive")
	if err != nil {
		http.Error(w, "field archive is required", http.StatusBadRequest)
		return
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 96<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx := context.WithoutCancel(r.Context())
	var results []Result
	if strings.HasSuffix(strings.ToLower(hdr.Filename), ".zip") {
		results, err = s.Judge.Zip(ctx, raw)
		if err != nil {
			http.Error(w, "bad zip: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		results = []Result{s.Judge.File(ctx, hdr.Filename, raw)}
	}

	id := newID()
	s.mu.Lock()
	if s.subs == nil {
		s.subs = map[string][]Result{}
	}
	s.subs[id] = results
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"id": id, "files": results})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	results, ok := s.subs[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"id": r.PathValue("id"), "files": results})
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("sub-%p", &b)
	}
	return hex.EncodeToString(b[:])
}
