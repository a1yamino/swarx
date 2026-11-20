package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

var quotaIndicators = []string{
	"quota_exhausted",
	"quota exceeded",
	"exceeded your current quota",
	"insufficient_quota",
	"rate_limit",
	"rate limit",
	"too many requests",
	"resource_exhausted",
	"usage limit",
	"billing limit",
	"credit balance",
	"credits exhausted",
	"out of quota",
	"http 429",
	"status 429",
}

// ClassifyError maps an underlying ACP JSON-RPC, process, or transport error
// into a structured *protocol.Error so schedulers can distinguish
// `quota_exhausted` (triggering profile fallback/switch) from driver runtime
// errors and timeouts.
func ClassifyError(driver string, err error, stderr string) *protocol.Error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}

	details := map[string]any{}
	if driver != "" {
		details["driver"] = driver
	}
	trimmedStderr := strings.TrimSpace(stderr)
	if trimmedStderr != "" {
		details["stderr"] = trimmedStderr
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return protocol.WrapError(protocol.ErrTimeout, fmt.Sprintf("acp driver %q timed out", driver), err).
			WithRetryable(true).
			WithDetails(details)
	}

	// Check ACP JSON-RPC RequestError first.
	var reqErr *sdk.RequestError
	if errors.As(err, &reqErr) {
		details["rpc_code"] = reqErr.Code
		if len(reqErr.Data) > 0 {
			details["rpc_data"] = string(reqErr.Data)
		}
		combined := strings.ToLower(reqErr.Message + " " + string(reqErr.Data) + " " + trimmedStderr)
		if reqErr.Code == 429 || reqErr.Code == -32029 || matchesQuota(combined) {
			return protocol.WrapError(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted: %s", driver, reqErr.Message), err).
				WithRetryable(true).
				WithDetails(details)
		}
		if reqErr.Code == -32000 { // ACP auth_required
			return protocol.WrapError(protocol.ErrUnauthorized, fmt.Sprintf("driver %q authentication required: %s", driver, reqErr.Message), err).
				WithRetryable(false).
				WithDetails(details)
		}
		return protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q rpc error (%d): %s", driver, reqErr.Code, reqErr.Message), err).
			WithRetryable(reqErr.Code == -32603).
			WithDetails(details)
	}

	combined := strings.ToLower(err.Error() + " " + trimmedStderr)
	if matchesQuota(combined) {
		return protocol.WrapError(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted", driver), err).
			WithRetryable(true).
			WithDetails(details)
	}

	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q binary not found", driver), err).
			WithRetryable(false).
			WithDetails(details)
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(combined, "broken pipe") || strings.Contains(combined, "connection closed") {
		return protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q process exited unexpectedly", driver), err).
			WithRetryable(true).
			WithDetails(details)
	}

	return protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q runtime error", driver), err).
		WithRetryable(true).
		WithDetails(details)
}

// IsQuotaExhausted reports whether err indicates model/provider quota or rate
// limit exhaustion.
func IsQuotaExhausted(err error) bool {
	if err == nil {
		return false
	}
	if protocol.IsCode(err, protocol.ErrQuotaExhausted) {
		return true
	}
	return ClassifyError("", err, "").Code == protocol.ErrQuotaExhausted
}

// IsDriverUnavailable reports whether err indicates a driver startup, crash, or
// transport failure.
func IsDriverUnavailable(err error) bool {
	return protocol.IsCode(err, protocol.ErrDriverUnavailable)
}

func matchesQuota(lower string) bool {
	for _, needle := range quotaIndicators {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
