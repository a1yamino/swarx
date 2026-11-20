package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

// SubscribeOptions configures an SSE subscription to GET /v1/events.
type SubscribeOptions struct {
	TaskID      string
	LastEventID string
	// BufferSize sets the Events channel buffer capacity (defaults to 32).
	BufferSize int
}

// EventStream delivers real-time StreamEvent messages from open-swarmd.
type EventStream struct {
	events chan protocol.StreamEvent
	cancel context.CancelFunc
	done   chan struct{}

	mu  sync.Mutex
	err error
}

// Events returns the read-only channel of received StreamEvents. The channel
// is closed when the stream ends or Close() is called.
func (s *EventStream) Events() <-chan protocol.StreamEvent {
	return s.events
}

// Err returns the terminal error (if any) once Events() is closed. A clean
// Close() or context cancellation returns nil.
func (s *EventStream) Err() error {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close terminates the SSE subscription and waits for the reader goroutine to exit.
func (s *EventStream) Close() error {
	s.cancel()
	<-s.done
	return nil
}

// SubscribeEvents opens a Server-Sent Events stream against GET /v1/events.
func (c *Client) SubscribeEvents(ctx context.Context, opts SubscribeOptions) (*EventStream, error) {
	q := url.Values{}
	if opts.TaskID != "" {
		q.Set("task_id", opts.TaskID)
	}
	if opts.LastEventID != "" {
		q.Set("last_event_id", opts.LastEventID)
	}

	streamCtx, cancel := context.WithCancel(ctx)
	buildReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, buildURL(protocol.PathEvents, q), nil)
		if err != nil {
			return nil, protocol.WrapError(protocol.ErrInvalidArgument, "build SSE request", err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Cache-Control", "no-cache")
		if opts.LastEventID != "" {
			req.Header.Set("Last-Event-ID", opts.LastEventID)
		}
		c.applyAuthHeaders(req.Header)
		return req, nil
	}

	req, err := buildReq()
	if err != nil {
		cancel()
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil && c.autoStart && isDaemonUnreachable(err) && streamCtx.Err() == nil {
		if startErr := c.EnsureDaemon(streamCtx); startErr != nil {
			cancel()
			return nil, startErr
		}
		req, err = buildReq()
		if err != nil {
			cancel()
			return nil, err
		}
		resp, err = c.httpClient.Do(req)
	}
	if err != nil {
		cancel()
		return nil, classifyTransportError(streamCtx, err, c.socketPath)
	}

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		return nil, decodeHTTPError(resp.StatusCode, body)
	}

	bufSize := opts.BufferSize
	if bufSize <= 0 {
		bufSize = 32
	}

	stream := &EventStream{
		events: make(chan protocol.StreamEvent, bufSize),
		cancel: cancel,
		done:   make(chan struct{}),
	}

	go stream.readLoop(streamCtx, resp.Body)
	return stream, nil
}

func (s *EventStream) readLoop(ctx context.Context, body io.ReadCloser) {
	defer close(s.done)
	defer close(s.events)
	defer body.Close()

	// Ensure body.Read unblocks immediately on context cancellation.
	stopClose := context.AfterFunc(ctx, func() {
		_ = body.Close()
	})
	defer stopClose()

	reader := bufio.NewReaderSize(body, 16*1024)
	var (
		eventID   string
		eventType string
		dataLines []string
	)

	dispatch := func() error {
		if len(dataLines) == 0 {
			eventID = ""
			eventType = ""
			return nil
		}
		raw := strings.Join(dataLines, "\n")
		id := eventID
		evType := eventType
		eventID = ""
		eventType = ""
		dataLines = dataLines[:0]

		var ev protocol.StreamEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return protocol.WrapError(protocol.ErrInternal, "decode SSE stream event", err)
		}
		if ev.ID == "" && id != "" {
			ev.ID = id
		}
		if ev.Type == "" && evType != "" {
			ev.Type = protocol.StreamEventType(evType)
		}

		select {
		case s.events <- ev:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if derr := dispatch(); derr != nil {
					if !errors.Is(derr, context.Canceled) {
						s.setErr(derr)
					}
					return
				}
			case strings.HasPrefix(line, ":"):
				// SSE comment / keepalive ping.
			default:
				field, val, found := strings.Cut(line, ":")
				if found && strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				switch field {
				case "id":
					eventID = val
				case "event":
					eventType = val
				case "data":
					dataLines = append(dataLines, val)
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				if derr := dispatch(); derr != nil && !errors.Is(derr, context.Canceled) {
					s.setErr(derr)
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			s.setErr(protocol.WrapError(protocol.ErrDaemonUnavailable, "read SSE stream", err))
			return
		}
	}
}

func (s *EventStream) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}
