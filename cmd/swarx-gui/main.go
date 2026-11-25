package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image/color"
	"image/png"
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

	"github.com/a1yamino/swarx/internal/client"
)

func newDaemonClient(socketPath string) *client.Client {
	return client.New(client.Options{
		SocketPath:       socketPath,
		DisableAutoStart: true,
		RequestTimeout:   15 * time.Second,
		InteractiveUser:  true,
	})
}

type guiShell struct {
	mu                sync.Mutex
	wb                *Workbench
	win               *mygo.Window
	tray              *mygo.Tray
	trayPanel         *mygo.Window
	cancel            context.CancelFunc
	ready             bool
	pendingTaskID     string
	pendingNotifID    string
	pendingTrayOnly   bool
	lastAttnCount     int
	lastTopItems      []AttentionItem
}

func parseTaskFlagFromArgs(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		for _, prefix := range []string{"--task=", "-task="} {
			if strings.HasPrefix(arg, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(arg, prefix))
			}
		}
		if (arg == "--task" || arg == "-task") && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

func hasArgFlag(args []string, flags ...string) bool {
	for _, raw := range args {
		arg := strings.TrimSpace(raw)
		for _, flag := range flags {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return true
			}
		}
	}
	return false
}

func isTrayOnlySecondInstance(args []string) bool {
	if hasArgFlag(args, "--open-window", "-open-window") {
		return false
	}
	if parseTaskFlagFromArgs(args) != "" {
		return false
	}
	return hasArgFlag(args, "--tray", "-tray")
}

func notificationClickOpensWindow(hasOpenWindow bool) bool {
	return hasOpenWindow
}

func main() {
	socketFlag := flag.String("socket", client.DefaultSocketPath(), "path to swarxd Unix socket (default: $SWARX_SOCKET or ~/.local/state/swarx/swarxd.sock)")
	workspaceFlag := flag.String("workspace", "", "default workspace directory when starting a new foreground PTY session")
	cmdFlag := flag.String("cmd", "", "override the command for a new ordinary terminal (uses the task agent for automatic continuation and the bound command for resume)")
	taskFlag := flag.String("task", "", "focus the given task ID on startup")
	trayFlag := flag.Bool("tray", false, "start in silent menu bar companion mode without opening the main workbench window")
	openWindowFlag := flag.Bool("open-window", false, "explicitly open the main workbench window even if --tray was also passed")
	verifyStartup := flag.Bool("verify-startup", false, "verify libghostty-vt loading and notification capability inside App.WhenReady, then exit")
	bundleOut := flag.String("bundle-app", "", "build a minimal macOS .app bundle at the target path (with CFBundleIdentifier, AppIcon.icns, and libghostty-vt.dylib) and exit")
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
	daemonCli := newDaemonClient(*socketFlag)
	wb := NewWorkbench(daemonCli, *workspaceFlag, *cmdFlag)
	wb.EnablePrefs("")
	wb.EnableAutoSessionHooks(findSwarxBinary())
	ctx, cancel := context.WithCancel(context.Background())

	shell := &guiShell{
		wb:            wb,
		cancel:        cancel,
		pendingTaskID: strings.TrimSpace(*taskFlag),
	}

	if !mygo.App.RequestSingleInstanceLock() {
		cancel()
		return
	}

	// Keep the app alive in the menu bar / system tray when all windows close
	// so swarxd, hosted PTYs, and background workers continue seamlessly.
	mygo.App.OnWindowAllClosed(func() {})

	mygo.App.OnSecondInstance(func(args []string, _ string) {
		tid := parseTaskFlagFromArgs(args)
		trayOnly := isTrayOnlySecondInstance(args)
		shell.mu.Lock()
		ready := shell.ready
		if !ready {
			if tid != "" {
				shell.pendingTaskID = tid
			}
			if trayOnly {
				shell.pendingTrayOnly = true
			}
		}
		shell.mu.Unlock()
		if !ready {
			return
		}
		if trayOnly {
			shell.ensureTrayFlyout(ctx)
			return
		}
		shell.ensureWindow(ctx)
		if tid != "" {
			wb.SelectTaskByID(tid)
		}
	})

	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		shell.mu.Lock()
		ready := shell.ready
		shell.mu.Unlock()
		if ready && !hasVisibleWindows {
			shell.ensureWindow(ctx)
		}
	})

	mygo.App.OnNotificationClick(func(id string) {
		shell.mu.Lock()
		ready := shell.ready
		hasWin := shell.win != nil
		if !ready {
			shell.pendingNotifID = id
		}
		shell.mu.Unlock()
		if !ready {
			return
		}
		if notificationClickOpensWindow(hasWin) {
			shell.ensureWindow(ctx)
			wb.HandleNotificationClick(id)
			return
		}
		wb.FocusTrayTask(notificationTaskID(id))
		shell.ensureTrayFlyout(ctx)
	})

	// ALL mygo backend calls (NotificationsSupported, NewTray, NewWindow) MUST
	// execute strictly inside App.WhenReady after App.Run initializes the backend.
	mygo.App.WhenReady(func() {
		if !mygo.App.IsPackaged() && len(embeddedAppIconPNG) > 0 {
			_ = mygo.App.Dock.SetIcon(embeddedAppIconPNG)
		}
		notifySupported := mygo.NotificationsSupported()

		mygo.App.SetMenu(buildAppMenu(
			wb,
			func() { shell.ensureWindow(ctx) },
			func() {
				shell.shutdown()
				mygo.App.Quit()
			},
		))

		wb.SetCallbacks(
			func() {
				shell.mu.Lock()
				win := shell.win
				panel := shell.trayPanel
				shell.mu.Unlock()
				if win != nil {
					win.Invalidate()
				}
				if panel != nil {
					panel.Invalidate()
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
		wb.SetShellHooks(
			mygo.Shell.OpenPath,
			mygo.Shell.ShowItemInFolder,
			mygo.Shell.OpenExternal,
			mygo.Clipboard.WriteText,
		)
		wb.SetTrayHooks(
			func() { shell.closeTrayFlyout() },
			func() {
				shell.closeTrayFlyout()
				shell.ensureWindow(ctx)
			},
		)
		wb.SetOSChrome(func(attnCount int, topTitle string, topItems []AttentionItem) {
			mygo.App.SetBadgeCount(attnCount)
			shell.mu.Lock()
			win := shell.win
			tray := shell.tray
			shell.lastAttnCount = attnCount
			shell.lastTopItems = slices.Clone(topItems)
			shell.mu.Unlock()
			if win != nil && topTitle != "" {
				win.SetTitle(topTitle)
			}
			if tray != nil {
				if attnCount > 0 {
					tray.SetTitle(fmt.Sprintf(" %d", attnCount))
				} else {
					tray.SetTitle("")
				}
				if runtime.GOOS == "linux" {
					tray.SetMenu(shell.buildTrayMenu(ctx, attnCount, topItems))
				}
			}
		})

		trayOpts := mygo.TrayOptions{
			ID:              "io.swarx.workbench.tray",
			Icon:            renderTrayTemplatePNG(),
			IconIsTemplate:  true,
			MonospacedTitle: true,
			ToolTip:         "Swarx Desktop Workbench",
		}
		if runtime.GOOS == "linux" {
			trayOpts.Menu = shell.buildTrayMenu(ctx, 0, nil)
		}
		if tray, err := mygo.NewTray(trayOpts); err == nil {
			shell.mu.Lock()
			shell.tray = tray
			shell.mu.Unlock()
			if runtime.GOOS != "linux" {
				tray.OnClick(func() { shell.toggleTrayFlyout(ctx) })
				tray.OnRightClick(func() {
					shell.closeTrayFlyout()
					shell.mu.Lock()
					attn := shell.lastAttnCount
					items := slices.Clone(shell.lastTopItems)
					shell.mu.Unlock()
					tray.SetMenu(shell.buildTrayMenu(ctx, attn, items))
					defer tray.SetMenu(nil)
					tray.PopUpMenu()
				})
			}
			mygo.App.OnWillQuit(func(*mygo.QuitEvent) { tray.Destroy() })
		}

		shell.mu.Lock()
		shell.ready = true
		pendingTask := shell.pendingTaskID
		pendingNotif := shell.pendingNotifID
		pendingTrayOnly := shell.pendingTrayOnly
		shell.pendingTaskID = ""
		shell.pendingNotifID = ""
		shell.pendingTrayOnly = false
		shell.mu.Unlock()

		silentTray := (*trayFlag && !*openWindowFlag && pendingTask == "") || (pendingTrayOnly && pendingTask == "")
		if silentTray {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
			if pendingNotif != "" {
				wb.FocusTrayTask(notificationTaskID(pendingNotif))
				shell.ensureTrayFlyout(ctx)
			}
		} else {
			shell.ensureWindow(ctx)
			if pendingNotif != "" {
				wb.HandleNotificationClick(pendingNotif)
			} else if pendingTask != "" {
				wb.SelectTaskByID(pendingTask)
			}
		}

		go func() {
			maybeLazyStartDaemon(ctx, daemonCli)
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

func (s *guiShell) buildTrayMenu(ctx context.Context, attnCount int, topItems []AttentionItem) *mygo.Menu {
	items := make([]*mygo.MenuItem, 0, len(topItems)+6)
	if len(topItems) > 0 {
		items = append(items, &mygo.MenuItem{
			Label:    fmt.Sprintf("待处理阻塞 (%d)", attnCount),
			Disabled: true,
		})
		for _, item := range topItems {
			it := item
			items = append(items, &mygo.MenuItem{
				Label: fmt.Sprintf("%s · %s", it.TaskTitle, it.Badge),
				Click: func(*mygo.MenuItem, *mygo.Window) {
					s.ensureWindow(ctx)
					s.wb.jumpToAttention(it)
				},
			})
		}
		items = append(items, mygo.Separator())
	}
	items = append(items,
		&mygo.MenuItem{
			Label: "显示 Swarx 工作台",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				s.ensureWindow(ctx)
			},
		},
		&mygo.MenuItem{
			Label: "刷新状态",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				go func() {
					rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
					defer rcancel()
					_ = s.wb.RefreshAll(rctx)
				}()
			},
		},
		mygo.Separator(),
		&mygo.MenuItem{
			Label:       "退出工作台（保持 daemon 运行）",
			Accelerator: "CmdOrCtrl+Q",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				s.shutdown()
				mygo.App.Quit()
			},
		},
	)
	return mygo.NewMenu(items)
}

func renderTrayTemplatePNG() []byte {
	img := iconSwarxConstellation.Image(32, 32, color.Black)
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func (s *guiShell) ensureWindow(ctx context.Context) {
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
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
		Title:                "Swarx 工作台",
		Width:                1420,
		Height:               840,
		MinWidth:             980,
		MinHeight:            620,
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TitleBarHeight:       swarxHeaderHeight,
		TrafficLightPosition: &mygo.Point{X: 14, Y: 8},
		Vibrancy:             mygo.VibrancySidebar,
		StateKey:             "swarx-main-window",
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

func (s *guiShell) closeTrayFlyout() {
	s.mu.Lock()
	panel := s.trayPanel
	s.trayPanel = nil
	s.mu.Unlock()
	if panel != nil {
		panel.Close()
	}
}

func (s *guiShell) toggleTrayFlyout(ctx context.Context) {
	s.mu.Lock()
	existing := s.trayPanel
	s.mu.Unlock()
	if existing != nil {
		s.closeTrayFlyout()
		return
	}
	s.ensureTrayFlyout(ctx)
}

func (s *guiShell) ensureTrayFlyout(ctx context.Context) {
	s.mu.Lock()
	existing := s.trayPanel
	tray := s.tray
	s.mu.Unlock()
	if existing != nil {
		existing.Show()
		existing.Focus()
		existing.Invalidate()
		go func() {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			defer rcancel()
			_ = s.wb.RefreshAll(rctx)
		}()
		return
	}
	if tray == nil {
		return
	}
	go func() {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		defer rcancel()
		_ = s.wb.RefreshAll(rctx)
	}()
	panel := mygo.NewFlyout(mygo.FlyoutOptions{
		Tray:       tray,
		Placement:  mygo.PlacementBottom,
		Gap:        4,
		Width:      328,
		FitContent: true,
		MinHeight:  160,
		MaxHeight:  460,
		Focusable:  true,
		Shadow:     true,
		Popover:    true,
		Content: ui.View(func(c *ui.Context) {
			s.wb.TrayView(c)
		}),
	})
	panel.OnClosed(func() {
		s.mu.Lock()
		if s.trayPanel == panel {
			s.trayPanel = nil
		}
		s.mu.Unlock()
	})
	s.mu.Lock()
	s.trayPanel = panel
	s.mu.Unlock()
}

func (s *guiShell) shutdown() {
	s.closeTrayFlyout()
	s.cancel()
	s.wb.DetachPTY()
}

// maybeLazyStartDaemon makes a best-effort, non-fatal attempt to start
// swarxd if the Unix socket is unreachable and a `swarx` binary is
// available alongside the GUI executable or in PATH.
func maybeLazyStartDaemon(ctx context.Context, c *client.Client) {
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
