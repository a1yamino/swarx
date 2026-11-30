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

func (a *App) cmdOpen(_ context.Context, g *globalOpts, args []string) int {
	var taskID string
	fs := a.newFlagSet("open", g)
	fs.StringVar(&taskID, "task", "", "Task ID to focus in the desktop workbench (default $SWARX_TASK_ID)")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)

	exePath, _ := os.Executable()
	bin, cmdArgs, err := resolveGUILaunchCommand(
		runtime.GOOS,
		exePath,
		strings.TrimSpace(g.socketPath),
		taskID,
		os.Stat,
		a.LookPath,
	)
	if err != nil {
		return a.fail(*g, err)
	}

	if err := launchDetachedGUI(bin, cmdArgs...); err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "launch swarx desktop workbench", err))
	}

	res := guiLaunchResult{
		Command: bin,
		Args:    cmdArgs,
		TaskID:  taskID,
		Socket:  strings.TrimSpace(g.socketPath),
	}
	return a.succeed(*g, res, func(w io.Writer) {
		if taskID != "" {
			fmt.Fprintf(w, "Opened Swarx workbench focused on task %s\n", taskID)
			return
		}
		fmt.Fprintln(w, "Opened Swarx workbench")
	})
}

func (a *App) cmdTray(_ context.Context, g *globalOpts, args []string) int {
	fs := a.newFlagSet("tray", g)
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	exePath, _ := os.Executable()
	bin, cmdArgs, err := resolveGUILaunchCommandWithFlags(
		runtime.GOOS,
		exePath,
		strings.TrimSpace(g.socketPath),
		"",
		true,
		os.Stat,
		a.LookPath,
	)
	if err != nil {
		return a.fail(*g, err)
	}

	if err := launchDetachedGUI(bin, cmdArgs...); err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "launch swarx tray companion", err))
	}

	res := guiLaunchResult{
		Command: bin,
		Args:    cmdArgs,
		Socket:  strings.TrimSpace(g.socketPath),
		Mode:    "tray",
	}
	return a.succeed(*g, res, func(w io.Writer) {
		fmt.Fprintln(w, "Started Swarx menu bar tray companion (--tray)")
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
	statFn func(string) (os.FileInfo, error),
	lookPathFn func(string) (string, error),
) (string, []string, error) {
	return resolveGUILaunchCommandWithFlags(goos, exePath, socketPath, taskID, false, statFn, lookPathFn)
}

func resolveGUILaunchCommandWithFlags(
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

	guiBinName := "swarx-gui"
	if goos == "windows" {
		guiBinName += ".exe"
	}
	if strings.TrimSpace(exePath) != "" {
		sibling := filepath.Join(filepath.Dir(exePath), guiBinName)
		if info, err := statFn(sibling); err == nil && !info.IsDir() {
			return sibling, guiArgs, nil
		}
	}
	if lookPathFn != nil {
		if found, err := lookPathFn(guiBinName); err == nil && strings.TrimSpace(found) != "" {
			return found, guiArgs, nil
		}
	}

	return "", nil, protocol.Errorf(protocol.ErrNotFound, "could not locate %s or %s", guiBinName, macOSAppBundlePath)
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
