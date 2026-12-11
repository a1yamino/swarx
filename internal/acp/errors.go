package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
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
	wrap := func(code protocol.ErrorCode, msg string, retryable bool) *protocol.Error {
		return protocol.WrapError(code, msg, err).WithRetryable(retryable).WithDetails(details)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return wrap(protocol.ErrTimeout, fmt.Sprintf("acp driver %q timed out", driver), true)
	}

	// Check ACP JSON-RPC RequestError first.
	var reqErr *sdk.RequestError
	if errors.As(err, &reqErr) {
		details["rpc_code"] = reqErr.Code
		if len(reqErr.Data) > 0 {
			details["rpc_data"] = string(reqErr.Data)
		}
		combined := strings.ToLower(reqErr.Message + " " + string(reqErr.Data) + " " + trimmedStderr)
		switch {
		case reqErr.Code == 429 || reqErr.Code == -32029 || matchesQuota(combined):
			return wrap(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted: %s", driver, reqErr.Message), true)
		case reqErr.Code == -32000: // ACP auth_required
			return wrap(protocol.ErrUnauthorized, fmt.Sprintf("driver %q authentication required: %s", driver, reqErr.Message), false)
		default:
			return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q rpc error (%d): %s", driver, reqErr.Code, reqErr.Message), reqErr.Code == -32603)
		}
	}

	combined := strings.ToLower(err.Error() + " " + trimmedStderr)
	switch {
	case matchesQuota(combined):
		return wrap(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted", driver), true)
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q binary not found", driver), false)
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(combined, "broken pipe") || strings.Contains(combined, "connection closed"):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q process exited unexpectedly", driver), true)
	default:
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q runtime error", driver), true)
	}
}

// IsQuotaExhausted reports whether err indicates model/provider quota or rate
// limit exhaustion.
func IsQuotaExhausted(err error) bool {
	if err == nil {
		return false
	}
	return protocol.IsCode(err, protocol.ErrQuotaExhausted) || ClassifyError("", err, "").Code == protocol.ErrQuotaExhausted
}

func matchesQuota(lower string) bool {
	return slices.ContainsFunc(quotaIndicators, func(needle string) bool {
		return strings.Contains(lower, needle)
	})
}
