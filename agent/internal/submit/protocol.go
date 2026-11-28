package submit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	stateDone = "DONE"

	// StatusHacked means that the input successfully hacked the solution.
	StatusHacked = "HACKED"
	// StatusNotHacked means that the input was valid but did not hack it.
	StatusNotHacked = "NOT_HACKED"
	// StatusInvalidTest means that the input was rejected as an invalid test.
	StatusInvalidTest = "INVALID_TEST"
)

const maxResponseSize = 4 << 20

type wireResponse struct {
	SubmissionID string                  `json:"submission_id"`
	State        string                  `json:"state"`
	PollAfterMS  int64                   `json:"poll_after_ms"`
	Results      map[string]resultValues `json:"results"`
}

// resultValues handles both result shapes returned by the real service:
// "1-1":"HACKED" and "1-1":["NOT_HACKED"].
type resultValues []string

func (v *resultValues) UnmarshalJSON(raw []byte) error {
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		*v = resultValues{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return fmt.Errorf("result must be a string or an array of strings")
	}
	*v = resultValues(many)
	return nil
}

func decodeResponse(raw []byte) (wireResponse, error) {
	var response wireResponse
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&response); err != nil {
		return wireResponse{}, fmt.Errorf("decode submission response: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return wireResponse{}, fmt.Errorf("decode submission response: multiple JSON values")
		}
		return wireResponse{}, fmt.Errorf("decode submission response: %w", err)
	}
	if response.SubmissionID == "" {
		return wireResponse{}, fmt.Errorf("decode submission response: missing submission_id")
	}
	if response.State == "" {
		return wireResponse{}, fmt.Errorf("decode submission response: missing state")
	}
	if response.PollAfterMS < 0 || response.PollAfterMS > int64((time.Duration(1<<63-1))/time.Millisecond) {
		return wireResponse{}, fmt.Errorf("decode submission response: invalid poll_after_ms")
	}
	if response.State == stateDone {
		for pair, values := range response.Results {
			if err := validateVerdicts(values); err != nil {
				return wireResponse{}, fmt.Errorf("decode submission response for %s: %w", pair, err)
			}
		}
	}
	return response, nil
}

func validateVerdicts(values []string) error {
	if len(values) == 0 {
		return fmt.Errorf("empty result array")
	}
	for _, value := range values {
		switch value {
		case StatusHacked, StatusNotHacked, StatusInvalidTest:
		default:
			return fmt.Errorf("unknown result %q", value)
		}
	}
	return nil
}

func (s *Service) post(ctx context.Context, payload []byte, filename, key string) (wireResponse, error) {
	if len(payload) > MaxUpload {
		return wireResponse{}, fmt.Errorf("upload exceeds 15 MiB")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.server+"/api/v1/submissions", bytes.NewReader(payload))
	if err != nil {
		return wireResponse{}, fmt.Errorf("create submission request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", filename)
	req.Header.Set("Idempotency-Key", key)
	return s.do(req)
}

func (s *Service) get(ctx context.Context, id string) (wireResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.server+"/api/v1/submissions/"+url.PathEscape(id), nil)
	if err != nil {
		return wireResponse{}, fmt.Errorf("create polling request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	response, err := s.do(req)
	if err != nil {
		return wireResponse{}, err
	}
	if response.SubmissionID != id {
		return wireResponse{}, fmt.Errorf("polling response has submission_id %q, want %q", response.SubmissionID, id)
	}
	return response, nil
}

func (s *Service) do(req *http.Request) (wireResponse, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return wireResponse{}, fmt.Errorf("%s submissions: %w", req.Method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseSize))
		// Do not include the response body: a broken upstream could echo the
		// bearer token, and returned errors are commonly logged verbatim.
		return wireResponse{}, fmt.Errorf("%s submissions: unexpected HTTP status %s", req.Method, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return wireResponse{}, fmt.Errorf("read submission response: %w", err)
	}
	if len(raw) > maxResponseSize {
		return wireResponse{}, fmt.Errorf("read submission response: body exceeds %d bytes", maxResponseSize)
	}
	return decodeResponse(raw)
}

func validateServer(raw string, allowHTTP bool) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid server URL: %w", err)
	}
	if u.Host == "" || (u.Scheme != "https" && !(allowHTTP && u.Scheme == "http")) {
		if allowHTTP {
			return "", fmt.Errorf("server URL must use HTTPS, or HTTP with AllowHTTP enabled")
		}
		return "", fmt.Errorf("server URL must use HTTPS")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("server URL must not contain credentials, a query, or a fragment")
	}
	return raw, nil
}
