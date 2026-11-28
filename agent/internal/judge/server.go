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

// Server exposes the judge over the cabinet's submission shape: a multipart
// POST of one .in file or one ZIP to /submissions, a JSON record of a past
// submission at /submissions/{id}. It exists so the whole loop — export,
// upload, verdict — can be rehearsed with no contest behind it.
type Server struct {
	Judge *Judge

	mu   sync.Mutex
	subs map[string][]Result
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /submissions", s.submit)
	mux.HandleFunc("GET /submissions/{id}", s.get)
	return mux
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
