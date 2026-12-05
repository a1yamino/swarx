package main

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/testutil"
)

func updateRedirect(location string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": []string{location}},
		Body:       http.NoBody,
	}
}

func TestWorkbenchStartupUpdateNotice(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
		notify   bool
	}{
		{"newer", "/a1yamino/swarx/releases/tag/v1.10.0", true},
		{"current", "/a1yamino/swarx/releases/tag/v1.9.0", false},
		{"local ahead", "/a1yamino/swarx/releases/tag/v1.8.0", false},
		{"no releases", "/a1yamino/swarx/releases", false},
		{"offline", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := NewWorkbench(nil, "", "")
			var requests atomic.Int32
			w.enableUpdateChecks(t.Context(), "1.9.0", &http.Client{Transport: releaseTestTransport(func(*http.Request) (*http.Response, error) {
				requests.Add(1)
				if tc.location == "" {
					return nil, errors.New("offline")
				}
				return updateRedirect(tc.location), nil
			})})
			var opened string
			w.SetShellHooks(nil, nil, func(url string) error { opened = url; return nil }, nil)
			view := ui.NewTester(w.View, 1100, 700)
			w.beginUpdateCheck(startupUpdateCheck)
			waitUI(t, view, "startup query completed", func() bool { return w.updates.pending == noUpdateCheck })
			w.beginUpdateCheck(startupUpdateCheck) // Reopening the same workbench.
			if requests.Load() != 1 || w.updates.pending != noUpdateCheck || w.updates.open || opened != "" {
				t.Fatalf("startup or reopen performed an extra action (requests=%d, dialog=%t, URL=%q)", requests.Load(), w.updates.open, opened)
			}
			if !tc.notify {
				if w.store.lastNotice != "" || view.HasText("查看新版") {
					t.Fatalf("unexpected startup notice: %q", w.store.lastNotice)
				}
				return
			}
			if !view.HasText("Swarx 1.10.0 已发布") {
				t.Fatalf("newer release is missing from the workbench: %q", view.Texts())
			}
			if err := view.Click("查看新版"); err != nil || opened != "https://github.com/a1yamino/swarx/releases/tag/v1.10.0" {
				t.Fatalf("update notice action opened %q, click error %v", opened, err)
			}
		})
	}
}

func TestWorkbenchManualUpdateDuringStartupAndRetry(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	var requests atomic.Int32
	allowReply := make(chan struct{})
	w.enableUpdateChecks(t.Context(), "1.9.0", &http.Client{Transport: releaseTestTransport(func(req *http.Request) (*http.Response, error) {
		if requests.Add(1) == 1 {
			select {
			case <-allowReply:
				return nil, errors.New("offline")
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return updateRedirect("/a1yamino/swarx/releases/tag/v1.10.0"), nil
	})})
	var opened string
	w.SetShellHooks(nil, nil, func(url string) error { opened = url; return nil }, nil)
	view := ui.NewTester(w.View, 1100, 700)
	w.beginUpdateCheck(startupUpdateCheck)
	item := buildAppMenu(w, func() {}, func() {}).ItemByID("check-for-updates")
	if item == nil || item.Hidden || item.Label != "检查更新…" {
		t.Fatal("missing Check for Updates menu item")
	}
	item.Click(item, nil)
	item.Click(item, nil)
	view.Frame()
	if !view.HasText("正在检查更新…") {
		t.Fatalf("manual check did not show its pending state: %q", view.Texts())
	}
	close(allowReply)
	waitUI(t, view, "offline failure visible", func() bool { return view.HasText("无法检查更新") })
	if requests.Load() != 1 || view.HasText("已是最新版本") {
		t.Fatalf("manual check failed to share the startup request (requests=%d)", requests.Load())
	}
	testutil.NoError(t, view.Click("重试"))
	waitUI(t, view, "new version visible after retry", func() bool { return view.HasText("发现新版本 1.10.0") })
	if view.HasText("查看新版") || !view.HasText("当前版本 1.9.0。可前往发布页查看更新内容并下载桌面版。") {
		t.Fatalf("manual check displayed the wrong result: %q", view.Texts())
	}
	if err := view.Click("打开发布页"); err != nil || requests.Load() != 2 || opened != "https://github.com/a1yamino/swarx/releases/tag/v1.10.0" {
		t.Fatalf("manual update action opened %q after %d requests, click error %v", opened, requests.Load(), err)
	}
}
