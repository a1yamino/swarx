package testutil

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// WriteJSON sends a fixture response with the same headers as the daemon.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type RecordedRequest struct {
	Method  string
	Path    string
	Query   string
	Headers http.Header
	Body    map[string]any
}

type RequestLog struct {
	mu       sync.Mutex
	requests []RecordedRequest
}

// Wrap records ordinary HTTP requests and passes their raw body to next.
func (l *RequestLog) Wrap(next func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		l.mu.Lock()
		l.requests = append(l.requests, RecordedRequest{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Headers: r.Header.Clone(),
			Body:    body,
		})
		l.mu.Unlock()
		next(w, r, raw)
	}
}

func (l *RequestLog) Count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.requests)
}

func (l *RequestLog) Last() RecordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.requests[len(l.requests)-1]
}
