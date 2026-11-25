package client

import (
	"encoding/json"
	"net/http"

	"github.com/a1yamino/swarx/internal/protocol"
)

func encodeManagedSession(opts Options) string {
	if opts.ManagedSession == nil || opts.WorkerToken != "" || opts.WorkerID != "" {
		return ""
	}
	raw, _ := json.Marshal(opts.ManagedSession)
	return string(raw)
}

func (c *Client) applyManagedSessionHeader(h http.Header) {
	if c.managedSession != "" {
		h.Set(protocol.HeaderManagedSession, c.managedSession)
	}
}
