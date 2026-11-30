package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

type updateState string

const (
	updateAvailable  updateState = "available"
	updateCurrent    updateState = "current"
	updateAhead      updateState = "ahead"
	updateUnreleased updateState = "unreleased"
)

type updateResult struct {
	State         updateState
	LatestVersion string
}

const (
	swarxReleaseHost = "github.com"
	swarxReleasePath = "/a1yamino/swarx/releases"
	swarxReleaseURL  = "https://" + swarxReleaseHost + swarxReleasePath
)

var stableReleaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func checkForUpdate(ctx context.Context, client *http.Client, currentVersion string) (updateResult, error) {
	current := stableReleaseVersion.FindStringSubmatch(currentVersion)
	if current == nil {
		return updateResult{}, fmt.Errorf("当前 Swarx 版本号 %q 无法识别，请使用正式发布的版本检查更新", currentVersion)
	}
	if client == nil {
		return updateResult{}, errors.New("更新检查未配置网络客户端，请重新打开 Swarx 后重试")
	}
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, swarxReleaseURL+"/latest", nil)
	if err != nil {
		return updateResult{}, fmt.Errorf("无法开始检查更新，请重新打开 Swarx 后重试（%w）", err)
	}

	// Read only the first response. GitHub communicates the release through Location.
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return updateResult{}, fmt.Errorf("连接 GitHub 超时，请稍后重试（%w）", err)
		case errors.Is(err, context.Canceled):
			return updateResult{}, fmt.Errorf("已取消检查更新（%w）", err)
		default:
			return updateResult{}, fmt.Errorf("无法连接 GitHub，请检查网络后重试（%w）", err)
		}
	}
	if resp.Body != nil {
		defer resp.Body.Close()
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	case http.StatusNotFound:
		return updateResult{}, errors.New("GitHub 找不到 Swarx 发布页面（HTTP 404），请稍后重试")
	case http.StatusForbidden:
		return updateResult{}, errors.New("GitHub 拒绝了更新请求（HTTP 403），请稍后重试")
	case http.StatusTooManyRequests:
		return updateResult{}, errors.New("GitHub 请求频率受限（HTTP 429），请稍后重试")
	default:
		return updateResult{}, fmt.Errorf("GitHub 返回了意外的响应（HTTP %d），请稍后重试", resp.StatusCode)
	}

	location := resp.Header.Get("Location")
	target, err := req.URL.Parse(location)
	if err != nil || target.Scheme != "https" || target.Host != swarxReleaseHost ||
		(location != target.Path && location != "https://"+swarxReleaseHost+target.Path) {
		return updateResult{}, errors.New("GitHub 返回了无法识别的发布地址，请查看 Swarx 官方发布页")
	}
	if target.Path == swarxReleasePath {
		return updateResult{State: updateUnreleased}, nil
	}
	version, ok := strings.CutPrefix(target.Path, swarxReleasePath+"/tag/v")
	if !ok {
		return updateResult{}, errors.New("GitHub 返回了无法识别的发布地址，请查看 Swarx 官方发布页")
	}
	latest := stableReleaseVersion.FindStringSubmatch(version)
	if latest == nil {
		return updateResult{}, errors.New("GitHub 返回了无法识别的发布版本号，请查看 Swarx 官方发布页")
	}

	result := updateResult{State: updateCurrent, LatestVersion: version}
	switch compareStableVersions(current[1:], latest[1:]) {
	case -1:
		result.State = updateAvailable
	case 1:
		result.State = updateAhead
	}
	return result, nil
}

func releasePageURL(version string) string {
	if !stableReleaseVersion.MatchString(version) {
		return ""
	}
	return swarxReleaseURL + "/tag/v" + version
}

func compareStableVersions(a, b []string) int {
	for i := range a {
		// Valid components have no leading zeroes, so length compares magnitude
		// without imposing an integer size limit absent from the release format.
		if order := cmp.Compare(len(a[i]), len(b[i])); order != 0 {
			return order
		}
		if order := strings.Compare(a[i], b[i]); order != 0 {
			return order
		}
	}
	return 0
}
