package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/testutil"
)

func TestCheckForUpdateReleaseRedirect(t *testing.T) {
	for _, tt := range []struct {
		name     string
		current  string
		status   int
		location string
		want     updateResult
		wantErr  string
	}{
		{"unreleased", "1.9.12", 302, "https://github.com/a1yamino/swarx/releases", updateResult{State: updateUnreleased}, ""},
		{"newer minor", "1.9.12", 302, "/a1yamino/swarx/releases/tag/v1.10.0", updateResult{updateAvailable, "1.10.0"}, ""},
		{"current", "1.10.0", 307, "https://github.com/a1yamino/swarx/releases/tag/v1.10.0", updateResult{updateCurrent, "1.10.0"}, ""},
		{"ahead", "10.0.0", 301, "/a1yamino/swarx/releases/tag/v9.10.0", updateResult{updateAhead, "9.10.0"}, ""},
		{"large component", "1.0.18446744073709551615", 302, "/a1yamino/swarx/releases/tag/v1.0.18446744073709551616", updateResult{updateAvailable, "1.0.18446744073709551616"}, ""},
		{"not found", "1.9.12", 404, "", updateResult{}, "HTTP 404"},
		{"forbidden", "1.9.12", 403, "", updateResult{}, "HTTP 403"},
		{"rate limited", "1.9.12", 429, "", updateResult{}, "请求频率受限"},
		{"unexpected status", "1.9.12", 200, "", updateResult{}, "HTTP 200"},
		{"missing location", "1.9.12", 302, "", updateResult{}, "发布地址"},
		{"invalid location", "1.9.12", 302, "/a1yamino/swarx/releases/tag/%broken", updateResult{}, "发布地址"},
		{"different origin", "1.9.12", 302, "https://github.example/a1yamino/swarx/releases/tag/v1.10.0", updateResult{}, "发布地址"},
		{"different repository", "1.9.12", 302, "/someone/swarx/releases/tag/v1.10.0", updateResult{}, "发布地址"},
		{"insecure location", "1.9.12", 302, "http://github.com/a1yamino/swarx/releases/tag/v1.10.0", updateResult{}, "发布地址"},
		{"changed path", "1.9.12", 302, "/a1yamino/swarx/releases/tag/v1.10.0?redirect=true", updateResult{}, "发布地址"},
		{"prerelease tag", "1.9.12", 302, "/a1yamino/swarx/releases/tag/v1.10.0-beta", updateResult{}, "发布版本号"},
		{"noncanonical tag", "1.9.12", 302, "/a1yamino/swarx/releases/tag/v1.010.0", updateResult{}, "发布版本号"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "HEAD" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("expected an anonymous HEAD request, got %s", r.Method)
				}
				if tt.location != "" {
					w.Header().Set("Location", tt.location)
				}
				w.WriteHeader(tt.status)
			}))
			defer server.Close()
			localURL, err := url.Parse(server.URL)
			testutil.NoError(t, err)
			client := server.Client()
			transport := client.Transport
			requests := 0
			client.Transport = releaseTestTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.String() != "https://github.com/a1yamino/swarx/releases/latest" {
					t.Errorf("unexpected request URL %s", req.URL)
					return nil, errors.New("unexpected request URL")
				}
				local := req.Clone(req.Context())
				local.URL.Scheme, local.URL.Host = localURL.Scheme, localURL.Host
				local.Host = localURL.Host
				return transport.RoundTrip(local)
			})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := checkForUpdate(ctx, client, tt.current)
			if requests != 1 || result != tt.want {
				t.Errorf("result = %+v, requests = %d, want %+v and one request", result, requests, tt.want)
			}
			if tt.wantErr == "" {
				testutil.NoError(t, err)
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckForUpdateErrors(t *testing.T) {
	dialErr := errors.New("network unavailable")
	client := &http.Client{Transport: releaseTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, dialErr
	})}
	for _, version := range []string{"", "v1.2.3", "1.2", "1.2.03"} {
		_, err := checkForUpdate(context.Background(), client, version)
		if err == nil || !strings.Contains(err.Error(), "当前 Swarx 版本号") || errors.Is(err, dialErr) {
			t.Errorf("local version %q did not fail before transport: %v", version, err)
		}
	}
	_, err := checkForUpdate(context.Background(), client, "1.2.3")
	if !errors.Is(err, dialErr) || !strings.Contains(err.Error(), "检查网络") {
		t.Fatalf("network failure was not actionable: %v", err)
	}
	if _, err := checkForUpdate(context.Background(), nil, "1.2.3"); err == nil {
		t.Fatal("missing client did not fail")
	}
	client = &http.Client{Timeout: time.Millisecond, Transport: releaseTestTransport(func(req *http.Request) (*http.Response, error) {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Second):
			return nil, errors.New("missing transport timeout")
		}
	})}
	_, err = checkForUpdate(context.Background(), client, "1.2.3")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("client timeout was not surfaced: %v", err)
	}
}

func TestReleasePageURL(t *testing.T) {
	if actual := releasePageURL("1.10.0"); actual != "https://github.com/a1yamino/swarx/releases/tag/v1.10.0" {
		t.Fatalf("unexpected release URL %q", actual)
	}
	for _, version := range []string{"", "v1.10.0", "1.10.0/../", "1.10.0?url=https://example.com", "1.10.0-beta"} {
		if actual := releasePageURL(version); actual != "" {
			t.Errorf("invalid version %q yielded release URL %q", version, actual)
		}
	}
}

type releaseTestTransport func(*http.Request) (*http.Response, error)

func (f releaseTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
