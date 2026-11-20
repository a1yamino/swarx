package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

type guiShell struct {
	mu      sync.Mutex
	wb      *Workbench
	win     *mygo.Window
	tray    *mygo.Tray
	cancel  context.CancelFunc
	libPath string
}

func main() {
	socketFlag := flag.String("socket", DefaultSocketPath(), "path to swarxd Unix socket (default: $SWARX_SOCKET or ~/.local/state/swarx/swarxd.sock)")
	workspaceFlag := flag.String("workspace", "", "default workspace directory when starting a new foreground PTY session")
	cmdFlag := flag.String("cmd", "", "override the foreground command (defaults to the selected task lead)")
	verifyStartup := flag.Bool("verify-startup", false, "verify libghostty-vt loading and notification capability inside App.WhenReady, then exit")
	bundleOut := flag.String("bundle-app", "", "build a minimal macOS .app bundle at the target path (with CFBundleIdentifier and libghostty-vt.dylib) and exit")
	bundleID := flag.String("bundle-id", defaultBundleID, "CFBundleIdentifier used with --bundle-app")
	flag.Parse()

	if err := terminal.Load(); err != nil {
		log.Fatalf("terminal.Load failed: %v", err)
	}
	libPath, err := terminal.LibraryPath()
	if err != nil {
		log.Fatalf("terminal.LibraryPath failed: %v", err)
	}

	if *bundleOut != "" {
		appPath, err := BuildAppBundle(BundleOptions{
			OutputDir:      *bundleOut,
			GhosttyLibPath: libPath,
			BundleID:       *bundleID,
		})
		if err != nil {
			log.Fatalf("BuildAppBundle failed: %v", err)
		}
		fmt.Printf("Built macOS app bundle: %s\n", appPath)
		return
	}

	if *verifyStartup {
		fmt.Printf("libghostty-vt loaded: %s\n", libPath)
		mygo.App.WhenReady(func() {
			fmt.Printf("NotificationsSupported: %v\n", mygo.NotificationsSupported())
			mygo.App.Quit()
		})
		if err := mygo.App.Run(); err != nil {
			log.Fatalf("App.Run failed during --verify-startup: %v", err)
		}
		return
	}

	if runtime.GOOS == "darwin" {
		// Finder launches bundles without the login shell's Homebrew paths.
		// The hosted lead must also be able to find the matching bundled CLI.
		paths := filepath.SplitList(os.Getenv("PATH"))
		if cli := findSwarxBinary(); cli != "" {
			dir := filepath.Dir(cli)
			if !slices.Contains(paths, dir) {
				paths = append([]string{dir}, paths...)
			}
		}
		for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
			if !slices.Contains(paths, dir) {
				paths = append(paths, dir)
			}
		}
		if err := os.Setenv("PATH", strings.Join(paths, string(os.PathListSeparator))); err != nil {
			log.Fatal(err)
		}
	}
	client := NewDaemonClient(*socketFlag)
	wb := NewWorkbench(client, *workspaceFlag, *cmdFlag)
	ctx, cancel := context.WithCancel(context.Background())

	shell := &guiShell{
		wb:      wb,
		cancel:  cancel,
		libPath: libPath,
	}

	// Keep the app alive in the menu bar / system tray when all windows close
	// so swarxd, hosted PTYs, and background workers continue seamlessly.
	mygo.App.OnWindowAllClosed(func() {})

	// ALL mygo backend calls (NotificationsSupported, NewTray, NewWindow) MUST
	// execute strictly inside App.WhenReady after App.Run initializes the backend.
	mygo.App.WhenReady(func() {
		notifySupported := mygo.NotificationsSupported()
		wb.SetRuntimeInfo(libPath, notifySupported)

		wb.SetCallbacks(
			func() {
				shell.mu.Lock()
				win := shell.win
				shell.mu.Unlock()
				if win != nil {
					win.Invalidate()
				}
			},
			func(id, title, subtitle, body string) {
				if !notifySupported {
					return
				}
				n := mygo.NewNotification(mygo.NotificationOptions{
					ID:       id,
					Title:    title,
					Subtitle: subtitle,
					Body:     body,
				})
				_ = n.Show()
			},
		)

		trayMenu := mygo.NewMenu([]*mygo.MenuItem{
			{
				Label: "显示 Swarx 工作台",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					shell.ensureWindow(ctx)
				},
			},
			{
				Label: "刷新状态",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					go func() {
						rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
						defer rcancel()
						_ = wb.RefreshAll(rctx)
					}()
				},
			},
			mygo.Separator(),
			{
				Label:       "退出工作台（保持 daemon 运行）",
				Accelerator: "CmdOrCtrl+Q",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					shell.shutdown()
					mygo.App.Quit()
				},
			},
		})
		if tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "io.swarx.workbench.tray",
			Title:   "Swarx",
			ToolTip: "Swarx Desktop Workbench",
			Menu:    trayMenu,
		}); err == nil {
			shell.mu.Lock()
			shell.tray = tray
			shell.mu.Unlock()
		}

		shell.ensureWindow(ctx)

		go func() {
			maybeLazyStartDaemon(ctx, client)
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			_ = wb.RefreshAll(rctx)
			rcancel()
			wb.RunEventLoop(ctx)
		}()
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
	shell.shutdown()
}

func (s *guiShell) ensureWindow(ctx context.Context) {
	s.mu.Lock()
	if s.win != nil {
		win := s.win
		s.mu.Unlock()
		win.Show()
		win.Focus()
		return
	}
	s.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:  "Swarx 工作台",
		Width:  1380,
		Height: 800,
		Content: ui.View(func(c *ui.Context) {
			s.wb.View(c)
		}),
	})
	win.OnClosed(func() {
		// Detach GUI terminal view only — hosted daemon PTY stays alive.
		s.wb.mu.Lock()
		s.wb.store.windowClosed = true
		s.wb.mu.Unlock()
		s.wb.DetachPTY()
		s.mu.Lock()
		s.win = nil
		s.mu.Unlock()
	})

	s.mu.Lock()
	s.win = win
	s.mu.Unlock()
	s.wb.mu.Lock()
	s.wb.store.windowClosed = false
	s.wb.mu.Unlock()

	// Reattach to hosted PTY and refresh task state whenever window opens.
	go func() {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		defer rcancel()
		_ = s.wb.RefreshAll(rctx)
	}()
}

func (s *guiShell) shutdown() {
	s.cancel()
	s.wb.DetachPTY()
}

// maybeLazyStartDaemon makes a best-effort, non-fatal attempt to start
// swarxd if the Unix socket is unreachable and a `swarx` binary is
// available alongside the GUI executable or in PATH.
func maybeLazyStartDaemon(ctx context.Context, c *DaemonClient) {
	if c == nil || ctx.Err() != nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, err := c.Health(probeCtx)
	cancel()
	if err == nil {
		return
	}

	bin := findSwarxBinary()
	if bin == "" {
		return
	}

	sockPath := c.SocketPath()
	sockDir := filepath.Dir(sockPath)
	if sockDir != "" && sockDir != "." {
		_ = os.MkdirAll(sockDir, 0o700)
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer devNull.Close()

	logFile := devNull
	if lf, err := os.OpenFile(filepath.Join(sockDir, "swarxd.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		logFile = lf
		defer lf.Close()
	}

	cmd := exec.Command(bin, "daemon", "--socket", sockPath)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if runtime.GOOS != "windows" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		return
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, herr := c.Health(pctx)
		pcancel()
		if herr == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func findSwarxBinary() string {
	name := "swarx"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}
