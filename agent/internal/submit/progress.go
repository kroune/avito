package submit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
)

// wireProgress is GET /api/v1/progress: every pair's verdict history for the
// team, including submissions made by hand or from another machine.
type wireProgress struct {
	Pending []string                `json:"pending_submissions"`
	Results map[string]resultValues `json:"results"`
}

// SyncProgress asks the server which pairs the team has already hacked and
// records each one that this state does not know about as an external,
// finished entry, so a run skips the pair and the exporter never spends a
// submission on it. It returns the pairs that were newly learned.
func (s *Service) SyncProgress(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.server+"/api/v1/progress", nil)
	if err != nil {
		return nil, fmt.Errorf("create progress request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET progress: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseSize))
		return nil, fmt.Errorf("GET progress: unexpected HTTP status %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, fmt.Errorf("read progress response: %w", err)
	}
	var progress wireProgress
	if err := json.Unmarshal(raw, &progress); err != nil {
		return nil, fmt.Errorf("decode progress response: %w", err)
	}

	unlock, err := lockState(ctx, s.lockPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()
	state, err := loadState(s.statePath)
	if err != nil {
		return nil, err
	}
	var learned []string
	for pair, verdicts := range progress.Results {
		hacked := false
		for _, v := range verdicts {
			if v == StatusHacked {
				hacked = true
			}
		}
		if !hacked || state.hacked(pair) {
			continue
		}
		if state.Entries[pair] == nil {
			state.Entries[pair] = map[string]*entry{}
		}
		key := "external:" + pair
		state.Entries[pair][key] = &entry{
			Pair: pair, InputSHA256: key, Filename: pair + ".in", SubmissionID: "external",
			State: stateDone, Verdicts: []string{StatusHacked},
		}
		learned = append(learned, pair)
	}
	sort.Strings(learned)
	if len(learned) == 0 {
		return nil, nil
	}
	return learned, saveState(s.statePath, state)
}
