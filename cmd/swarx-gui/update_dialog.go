package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type updateCheckOrigin int

const (
	noUpdateCheck updateCheckOrigin = iota
	startupUpdateCheck
	manualUpdateCheck
)

// All fields are owned by the workbench UI thread.
type desktopUpdates struct {
	version string
	lookup  func() (updateResult, error)
	started bool
	pending updateCheckOrigin
	open    bool
	result  updateResult
	err     error
}

func workbenchVersion() string {
	if mygo.App.IsPackaged() {
		return mygo.App.Version()
	}
	return defaultAppVersion
}

func (w *Workbench) enableUpdateChecks(appCtx context.Context, version string, client *http.Client) {
	w.updates.version = version
	w.updates.lookup = func() (updateResult, error) {
		ctx, cancel := context.WithTimeout(appCtx, 8*time.Second)
		defer cancel()
		return checkForUpdate(ctx, client, version)
	}
}

func (w *Workbench) beginUpdateCheck(origin updateCheckOrigin) {
	u := &w.updates
	if u.lookup == nil || (origin == startupUpdateCheck && u.started) {
		return
	}
	if origin == manualUpdateCheck {
		u.open = true
		w.requestRedraw()
	}
	// A manual click can claim the pending startup lookup for its dialog.
	inFlight := u.pending != noUpdateCheck
	u.pending = origin
	if inFlight {
		return
	}
	u.started = true
	lookup := u.lookup
	go func() {
		result, err := lookup()
		w.postUI(func() {
			origin := u.pending
			u.pending = noUpdateCheck
			u.result, u.err = result, err
			if origin == startupUpdateCheck && err == nil && result.State == updateAvailable {
				w.setToastAction("Swarx "+result.LatestVersion+" 已发布", "查看新版", func() {
					w.openReleasePage(result.LatestVersion)
				})
			}
		})
	}()
}

func (w *Workbench) openReleasePage(version string) {
	url := releasePageURL(version)
	w.mu.Lock()
	open := w.openURLFn
	w.mu.Unlock()
	if open == nil || open(url) != nil {
		w.setNotice("请在浏览器中打开 " + url)
	}
}

func (w *Workbench) renderUpdateDialog(c *ui.Context) {
	u := &w.updates
	if !u.open {
		return
	}
	var title, detail, cancelLabel string
	confirmLabel := "关闭"
	var action func()
	switch {
	case u.pending != noUpdateCheck:
		title = "正在检查更新…"
		detail = fmt.Sprintf("当前版本 %s。正在查询 GitHub 上的最新稳定版。", u.version)
	case u.err != nil:
		title, detail = "无法检查更新", u.err.Error()
		cancelLabel, confirmLabel = "关闭", "重试"
		action = func() { w.beginUpdateCheck(manualUpdateCheck) }
	case u.result.State == updateAvailable:
		title = "发现新版本 " + u.result.LatestVersion
		detail = fmt.Sprintf("当前版本 %s。可前往发布页查看更新内容并下载桌面版。", u.version)
		cancelLabel, confirmLabel = "稍后", "打开发布页"
		action = func() { w.openReleasePage(u.result.LatestVersion) }
	case u.result.State == updateCurrent:
		title = "已是最新版本"
		detail = fmt.Sprintf("你正在使用 Swarx %s。", u.version)
	case u.result.State == updateAhead:
		title = "当前版本高于最新稳定版"
		detail = fmt.Sprintf("你正在使用 Swarx %s，GitHub 上的最新稳定版是 %s。", u.version, u.result.LatestVersion)
	case u.result.State == updateUnreleased:
		title = "尚无稳定版"
		detail = fmt.Sprintf("当前版本 %s。GitHub 上还没有公开的稳定版。", u.version)
	}
	if swarxGlassAlertDialog(c, "update-dialog", swarxPaletteOf(c), &u.open, title, detail, cancelLabel, confirmLabel, false) == 1 && action != nil {
		action()
	}
}
