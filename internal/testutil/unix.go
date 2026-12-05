package testutil

import (
	"context"
	"net"
	"net/http"
	"os"
	"testing"
	"time"
)

// ShortTempDir keeps Unix socket addresses below the OS path limit.
func ShortTempDir(t testing.TB, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", pattern)
	NoError(t, err, "MkdirTemp")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// StartUnixHTTP starts serving on socket. The caller closes the server.
func StartUnixHTTP(t testing.TB, socket string, handler http.Handler) *http.Server {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	NoError(t, err, "listen unix "+socket)
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	return server
}

// StartUnixHTTPGracefully gives ordinary HTTP requests time to finish at cleanup.
func StartUnixHTTPGracefully(t testing.TB, socket string, handler http.Handler) {
	t.Helper()
	server := StartUnixHTTP(t, socket, handler)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
}
