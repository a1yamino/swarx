package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

// EnsureDaemon checks whether open-swarmd is reachable on the configured Unix
// socket; if not, it spawns the daemon in the background (when auto-start is
// enabled) and polls /v1/health until ready or the start timeout expires.
func (c *Client) EnsureDaemon(ctx context.Context) error {
	if c.probeHealth(ctx) == nil {
		return nil
	}
	if !c.autoStart {
		return protocol.Errorf(protocol.ErrDaemonUnavailable, "open-swarmd is not running at %s", c.socketPath).WithRetryable(true)
	}

	c.startMu.Lock()
	defer c.startMu.Unlock()

	// Re-check after acquiring lock so concurrent callers do not double-spawn.
	if c.probeHealth(ctx) == nil {
		return nil
	}

	startCtx, cancel := context.WithTimeout(ctx, c.startTimeout)
	defer cancel()

	if c.startDaemonFn != nil {
		if err := c.startDaemonFn(startCtx, c.socketPath); err != nil {
			return protocol.WrapError(protocol.ErrDaemonUnavailable, "start open-swarmd", err).WithRetryable(true)
		}
	} else {
		if err := c.spawnDaemonProcess(); err != nil {
			return protocol.WrapError(protocol.ErrDaemonUnavailable, "spawn open-swarmd process", err).WithRetryable(true)
		}
	}

	return c.waitUntilReady(startCtx)
}

func (c *Client) probeHealth(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	_, err := c.Health(probeCtx)
	return err
}

func (c *Client) waitUntilReady(ctx context.Context) error {
	delay := 25 * time.Millisecond
	const maxDelay = 150 * time.Millisecond

	var lastErr error
	for {
		if err := c.probeHealth(ctx); err == nil {
			return nil
		} else {
			lastErr = err
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return protocol.WrapError(
				protocol.ErrDaemonUnavailable,
				fmt.Sprintf("open-swarmd did not become ready at %s within %s", c.socketPath, c.startTimeout),
				lastErr,
			).WithRetryable(true)
		case <-timer.C:
		}
		if delay < maxDelay {
			delay *= 2
			if delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

func (c *Client) spawnDaemonProcess() error {
	socketDir := filepath.Dir(c.socketPath)
	if socketDir != "" && socketDir != "." {
		if err := os.MkdirAll(socketDir, 0o700); err != nil {
			return fmt.Errorf("create socket directory %s: %w", socketDir, err)
		}
	}

	bin := c.daemonBinary
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve open-swarm executable: %w", err)
		}
		bin = exe
	}
	args := c.daemonArgs
	if len(args) == 0 {
		args = []string{"daemon", "--socket", c.socketPath}
	}

	// Never let the background daemon inherit CLI/MCP stdin or stdout.
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer devNull.Close()

	logFile := devNull
	if lf, err := os.OpenFile(filepath.Join(socketDir, "open-swarmd.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		logFile = lf
		defer lf.Close()
	}

	cmd := exec.Command(bin, args...)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = daemonSysProcAttr()

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("exec %s: %w", bin, err)
	}
	// Release OS handle so daemon runs independently of the parent CLI/MCP process.
	_ = cmd.Process.Release()
	return nil
}

func isDaemonUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if errors.Is(opErr.Err, syscall.ENOENT) || errors.Is(opErr.Err, syscall.ECONNREFUSED) {
			return true
		}
		var sysErr *os.SyscallError
		if errors.As(opErr.Err, &sysErr) {
			if errors.Is(sysErr.Err, syscall.ENOENT) || errors.Is(sysErr.Err, syscall.ECONNREFUSED) {
				return true
			}
		}
	}
	return false
}
