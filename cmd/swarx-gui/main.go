package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image/color"
	"image/png"
	"log"
	"net/http"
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
	"github.com/a1yamino/swarx/internal/desktop"
)

func newDaemonClient(socketPath string) *client.Client {
	return client.New(client.Options{
		SocketPath:       socketPath,
		DisableAutoStart: true,
		RequestTimeout:   15 * time.Second,
		InteractiveUser:  true,
	})
}

func macOSStartupPath(path, cli, home string) string {
	paths := filepath.SplitList(path)
	if cli != "" {
		dir := filepath.Dir(cli)
		if !slices.Contains(paths, dir) {
			paths = append([]string{dir}, paths...)
		}
	}
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	for _, dir := range dirs {
		if !slices.Contains(paths, dir) {
			paths = append(paths, dir)
		}
	}
	return strings.Join(paths, string(os.PathListSeparator))
}

type guiShell struct {
	mu              sync.Mutex
	wb              *Workbench
	win             *mygo.Window
	tray            *mygo.Tray
	trayPanel       *mygo.Window
	cancel          context.CancelFunc
	ready           bool
	pendingTarget   trayWorkbenchTarget
	pendingNotifID  string
	pendingTrayOnly bool
	lastAttnCount   int
	lastTopItems    []AttentionItem
	workbenchBundle string // set only in the independent tray process
}

func parseTaskFlagFromArgs(args []string) string {
	return parseStringFlagFromArgs(args, "task")
}

func parseStringFlagFromArgs(args []string, name string) string {
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		for _, flag := range []string{"--" + name, "-" + name} {
			if value, ok := strings.CutPrefix(arg, flag+"="); ok {
				return strings.TrimSpace(value)
			}
			if arg == flag && i+1 < len(args) {
				return strings.TrimSpace(args[i+1])
			}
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
	trayTargetFlag := flag.String("tray-target", "", "focus the workbench target selected in the tray")
	trayFlag := flag.Bool("tray", false, "start in silent menu bar companion mode without opening the main workbench window")
	openWindowFlag := flag.Bool("open-window", false, "explicitly open the main workbench window even if --tray was also passed")
	verifyStartup := flag.Bool("verify-startup", false, "verify libghostty-vt loading, application version and notification capability, then exit")
	bundleOut := flag.String("bundle-app", "", "build the macOS workbench bundle with its menu bar companion and exit")
	bundleID := flag.String("bundle-id", defaultBundleID, "CFBundleIdentifier used with --bundle-app")
	bundleVersion := flag.String("bundle-version", defaultAppVersion, "application version used with --bundle-app")
	flag.Parse()

	exe, _ := os.Executable()
	workbenchBundle, independentTray := macOSWorkbenchBundle(exe)
	trayBundle := ""
	if workbenchBundle != "" {
		if info, err := os.Stat(desktop.TrayExecutablePath(workbenchBundle)); err == nil && !info.IsDir() {
			trayBundle = desktop.TrayBundlePath(workbenchBundle)
		}
	}
	if !independentTray && trayBundle != "" && *trayFlag && !*openWindowFlag && *taskFlag == "" && *trayTargetFlag == "" && *bundleOut == "" && !*verifyStartup {
		if err := openTrayBundle(trayBundle, *socketFlag); err != nil {
			log.Fatal(err)
		}
		return
	}

	var libPath string
	if !independentTray || *bundleOut != "" || *verifyStartup {
		if err := terminal.Load(); err != nil {
			log.Fatalf("terminal.Load failed: %v", err)
		}
		var err error
		libPath, err = terminal.LibraryPath()
		if err != nil {
			log.Fatalf("terminal.LibraryPath failed: %v", err)
		}
	}

	if *bundleOut != "" {
		appPath, err := BuildAppBundle(BundleOptions{
			OutputDir:      *bundleOut,
			GhosttyLibPath: libPath,
			BundleID:       *bundleID,
			Version:        *bundleVersion,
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
			fmt.Printf("ApplicationVersion: %s\n", workbenchVersion())
			fmt.Printf("NotificationsSupported: %v\n", mygo.NotificationsSupported())
			mygo.App.Quit()
		})
		if err := mygo.App.Run(); err != nil {
			log.Fatalf("App.Run failed during --verify-startup: %v", err)
		}
		return
	}

	if runtime.GOOS == "darwin" {
		// Finder launches bundles without the login shell's extra PATH entries.
		// The hosted lead must also be able to find the matching bundled CLI.
		home, _ := os.UserHomeDir()
		if err := os.Setenv("PATH", macOSStartupPath(os.Getenv("PATH"), findSwarxBinary(), home)); err != nil {
			log.Fatal(err)
		}
	}
	daemonCli := newDaemonClient(*socketFlag)
	defer daemonCli.Close()
	wb := NewWorkbench(daemonCli, *workspaceFlag, *cmdFlag)
	if independentTray {
		wb.store.windowClosed = true
	} else {
		wb.EnablePrefs("")
		wb.EnableAutoSessionHooks(findSwarxBinary())
	}
	ctx, cancel := context.WithCancel(context.Background())

	shell := &guiShell{
		wb:            wb,
		cancel:        cancel,
		pendingTarget: decodeTrayTarget(*trayTargetFlag, strings.TrimSpace(*taskFlag)),
	}
	if independentTray {
		shell.workbenchBundle = workbenchBundle
	}

	if !mygo.App.RequestSingleInstanceLock() {
		cancel()
		return
	}

	// Keep accepting requests to reopen the workbench or flyout after closing it.
	mygo.App.OnWindowAllClosed(func() {})

	mygo.App.OnSecondInstance(func(args []string, _ string) {
		target := decodeTrayTarget(parseStringFlagFromArgs(args, "tray-target"), parseTaskFlagFromArgs(args))
		trayOnly := isTrayOnlySecondInstance(args)
		shell.mu.Lock()
		ready := shell.ready
		if !ready {
			if target.TaskID != "" {
				shell.pendingTarget = target
			}
			if trayOnly {
				shell.pendingTrayOnly = true
			}
		}
		shell.mu.Unlock()
		if !ready {
			return
		}
		if independentTray || trayOnly {
			shell.ensureTrayFlyout(ctx)
			return
		}
		shell.openWorkbench(ctx, target)
	})

	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		shell.mu.Lock()
		ready := shell.ready
		shell.mu.Unlock()
		if ready && !independentTray && !hasVisibleWindows {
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
		if independentTray {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
		} else if !mygo.App.IsPackaged() && len(embeddedAppIconPNG) > 0 {
			_ = mygo.App.Dock.SetIcon(embeddedAppIconPNG)
		}
		hasTray := independentTray || trayBundle == ""
		// The tray owns system notifications when the installed app is split.
		notifySupported := hasTray && mygo.NotificationsSupported()

		if !independentTray {
			if runtime.GOOS == "darwin" {
				wb.enableUpdateChecks(ctx, workbenchVersion(), http.DefaultClient)
			}
			mygo.App.SetMenu(buildAppMenu(wb, func() { shell.ensureWindow(ctx) }, mygo.App.Quit))
		}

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
				if independentTray {
					shell.refreshTrayChrome()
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
			func(target trayWorkbenchTarget) { shell.openWorkbench(ctx, target) },
		)
		wb.SetOSChrome(func(attnCount int, topTitle string, topItems []AttentionItem) {
			if independentTray {
				return
			}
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

		if hasTray {
			shell.installTray(ctx)
		}

		shell.mu.Lock()
		shell.ready = true
		pendingTarget := shell.pendingTarget
		pendingNotif := shell.pendingNotifID
		pendingTrayOnly := shell.pendingTrayOnly
		shell.pendingTarget = trayWorkbenchTarget{}
		shell.pendingNotifID = ""
		shell.pendingTrayOnly = false
		shell.mu.Unlock()

		silentTray := independentTray || (*trayFlag && !*openWindowFlag && pendingTarget.TaskID == "") || (pendingTrayOnly && pendingTarget.TaskID == "")
		if silentTray {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
			if pendingNotif != "" {
				wb.FocusTrayTask(notificationTaskID(pendingNotif))
				shell.ensureTrayFlyout(ctx)
			}
		} else {
			shell.openWorkbench(ctx, pendingTarget)
			if pendingNotif != "" {
				wb.HandleNotificationClick(pendingNotif)
			}
		}

		go func() {
			maybeLazyStartDaemon(ctx, daemonCli)
			if !independentTray && trayBundle != "" {
				if err := openTrayBundle(trayBundle, daemonCli.SocketPath()); err != nil {
					wb.setNotice(fmt.Sprintf("无法启动状态栏伴侣：%v", err))
				}
			}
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

func (s *guiShell) installTray(ctx context.Context) {
	opts := mygo.TrayOptions{
		ID:              "io.swarx.workbench.tray",
		Icon:            renderTrayTemplatePNG(),
		IconIsTemplate:  true,
		MonospacedTitle: true,
		ToolTip:         "Swarx Desktop Workbench",
	}
	if runtime.GOOS == "linux" {
		opts.Menu = s.buildTrayMenu(ctx, 0, nil)
	}
	tray, err := mygo.NewTray(opts)
	if err != nil {
		s.wb.setNotice(fmt.Sprintf("无法创建状态栏图标：%v", err))
		log.Print(err)
		return
	}
	s.mu.Lock()
	s.tray = tray
	s.mu.Unlock()
	if runtime.GOOS != "linux" {
		tray.OnClick(func() { s.toggleTrayFlyout(ctx) })
		tray.OnRightClick(func() {
			s.closeTrayFlyout()
			s.mu.Lock()
			attn := s.lastAttnCount
			items := slices.Clone(s.lastTopItems)
			s.mu.Unlock()
			tray.SetMenu(s.buildTrayMenu(ctx, attn, items))
			defer tray.SetMenu(nil)
			tray.PopUpMenu()
		})
	}
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { tray.Destroy() })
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
					if s.workbenchBundle != "" {
						s.openWorkbench(ctx, trayWorkbenchTarget{TaskID: it.TaskID, Tab: &it.TargetTab})
					} else {
						s.ensureWindow(ctx)
						s.wb.jumpToAttention(it)
					}
				},
			})
		}
		items = append(items, mygo.Separator())
	}
	quitLabel := "退出工作台（保持 daemon 运行）"
	if s.workbenchBundle != "" {
		quitLabel = "退出状态栏伴侣"
	}
	items = append(items,
		&mygo.MenuItem{
			Label: "显示 Swarx 工作台",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				s.openWorkbench(ctx, trayWorkbenchTarget{})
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
			Label:       quitLabel,
			Accelerator: "CmdOrCtrl+Q",
			Click: func(*mygo.MenuItem, *mygo.Window) {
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
		s.wb.updates.open = false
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
	s.wb.beginUpdateCheck(startupUpdateCheck)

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
		if bundle, tray := macOSWorkbenchBundle(exe); tray {
			exe = filepath.Join(bundle, "Contents", "MacOS", defaultExecName)
		}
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
