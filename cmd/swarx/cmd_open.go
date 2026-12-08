package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/a1yamino/swarx/internal/desktop"
	"github.com/a1yamino/swarx/internal/protocol"
)

const macOSAppBundlePath = "/Applications/Swarx.app"

type guiLaunchResult struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
	TaskID  string   `json:"task_id,omitempty"`
	Socket  string   `json:"socket,omitempty"`
	Mode    string   `json:"mode,omitempty"`
}

func (a *invocation) cmdGUI(ctx context.Context, args []string) int {
	tray := a.name == "tray"
	res := guiLaunchResult{}
	fs := a.newFlagSet(a.name)
	if !tray {
		fs.StringVar(&res.TaskID, "task", "", "Task ID to focus in the desktop workbench (defaults to the current task context)")
	}
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	label := "desktop workbench"
	if tray {
		res.Mode = "tray"
		label = "tray companion"
	} else {
		if res.TaskID == "" {
			res.TaskID = fs.Arg(0)
		}
		taskID, err := a.resolveTaskIDFlag(ctx, res.TaskID)
		if err != nil {
			return a.fail(err)
		}
		res.TaskID = taskID
	}
	exe, _ := os.Executable()
	res.Socket = strings.TrimSpace(a.socketPath)
	bin, argv, err := resolveGUILaunchCommand(runtime.GOOS, exe, res.Socket, res.TaskID, tray, os.Stat, a.LookPath)
	if err != nil {
		return a.fail(err)
	}
	if err := launchDetachedGUI(bin, argv...); err != nil {
		return a.fail(protocol.WrapError(protocol.ErrInternal, "launch swarx "+label, err))
	}
	res.Command, res.Args = bin, argv
	return a.succeed(res, func(w io.Writer) {
		switch {
		case tray:
			fmt.Fprintln(w, "Started Swarx menu bar tray companion (--tray)")
		case res.TaskID != "":
			fmt.Fprintf(w, "Opened Swarx workbench focused on task %s\n", res.TaskID)
		default:
			fmt.Fprintln(w, "Opened Swarx workbench")
		}
	})
}

func launchDetachedGUI(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	if runtime.GOOS != "windows" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return nil
}

func resolveGUILaunchCommand(
	goos string,
	exePath string,
	socketPath string,
	taskID string,
	trayOnly bool,
	statFn func(string) (os.FileInfo, error),
	lookPathFn func(string) (string, error),
) (string, []string, error) {
	if statFn == nil {
		statFn = os.Stat
	}
	var guiArgs []string
	if trayOnly {
		guiArgs = append(guiArgs, "--tray")
	}
	if strings.TrimSpace(socketPath) != "" {
		guiArgs = append(guiArgs, "--socket", strings.TrimSpace(socketPath))
	}
	if strings.TrimSpace(taskID) != "" {
		guiArgs = append(guiArgs, "--task", strings.TrimSpace(taskID))
	}

	if goos == "darwin" {
		if trayOnly {
			if tray := packagedTrayExecutable(exePath, statFn); tray != "" {
				return tray, guiArgs, nil
			}
		}
		if info, err := statFn(macOSAppBundlePath); err == nil && info.IsDir() {
			openArgs := []string{"-a", macOSAppBundlePath}
			if trayOnly {
				openArgs = append(openArgs, "--hide")
			}
			if len(guiArgs) > 0 {
				openArgs = append(openArgs, "--args")
				openArgs = append(openArgs, guiArgs...)
			}
			return "open", openArgs, nil
		}
	}

	if found, guiBinName := findGUIBinary(goos, exePath, statFn, lookPathFn); found != "" {
		return found, guiArgs, nil
	} else {
		return "", nil, protocol.Errorf(protocol.ErrNotFound, "could not locate %s or %s", guiBinName, macOSAppBundlePath)
	}
}

func findGUIBinary(goos, exePath string, statFn func(string) (os.FileInfo, error), lookPathFn func(string) (string, error)) (string, string) {
	if statFn == nil {
		statFn = os.Stat
	}
	guiBinName := "swarx-gui"
	if goos == "windows" {
		guiBinName += ".exe"
	}
	if strings.TrimSpace(exePath) != "" {
		sibling := filepath.Join(filepath.Dir(exePath), guiBinName)
		if info, err := statFn(sibling); err == nil && !info.IsDir() {
			return sibling, guiBinName
		}
	}
	if lookPathFn != nil {
		if found, err := lookPathFn(guiBinName); err == nil && strings.TrimSpace(found) != "" {
			return found, guiBinName
		}
	}
	return "", guiBinName
}

func enclosingAppBundle(exePath string) string {
	macOSDir := filepath.Dir(exePath)
	contentsDir := filepath.Dir(macOSDir)
	bundle := filepath.Dir(contentsDir)
	if filepath.Base(macOSDir) == "MacOS" && filepath.Base(contentsDir) == "Contents" && filepath.Ext(bundle) == ".app" {
		return bundle
	}
	return ""
}

// A release keeps its resources next to the CLI, or in Contents/Resources
// when running the copy inside the macOS app. Follow a user's PATH symlink.
func executableResourceDir() (dir string, inApp bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", false
	}
	if bundle := enclosingAppBundle(exe); bundle != "" {
		return filepath.Join(bundle, "Contents", "Resources"), true
	}
	return filepath.Dir(exe), false
}

func packagedTrayExecutable(exePath string, statFn func(string) (os.FileInfo, error)) string {
	bundles := []string{macOSAppBundlePath}
	if callerBundle := enclosingAppBundle(exePath); callerBundle != "" && callerBundle != macOSAppBundlePath {
		bundles = append([]string{callerBundle}, bundles...)
	}
	for _, bundle := range bundles {
		tray := desktop.TrayExecutablePath(bundle)
		if info, err := statFn(tray); err == nil && info.Mode().IsRegular() {
			return tray
		}
	}
	return ""
}
