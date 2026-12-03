package main

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/a1yamino/swarx/internal/desktop"
	"github.com/egoist/mygo/plugins/terminal"
)

const (
	defaultBundleID     = "io.swarx.workbench"
	defaultBundleName   = "Swarx"
	defaultExecName     = "swarx-gui"
	defaultAppVersion   = "0.1.0"
	defaultIconFileName = "AppIcon.icns"
)

//go:embed assets/AppIcon.icns
var embeddedAppIconICNS []byte

//go:embed assets/AppIcon.png
var embeddedAppIconPNG []byte

// BundleOptions configures generating a minimal macOS .app bundle containing
// Info.plist, AppIcon.icns, libghostty-vt.dylib, and the menu bar app.
type BundleOptions struct {
	OutputDir      string
	BinaryPath     string
	GhosttyLibPath string
	IconPath       string
	BundleID       string
	AppName        string
	Version        string
}

// BuildAppBundle assembles a minimal macOS .app bundle directory layout:
//
//	<OutputDir>/Contents/Info.plist
//	<OutputDir>/Contents/MacOS/swarx-gui
//	<OutputDir>/Contents/Resources/AppIcon.icns
//	<OutputDir>/Contents/Resources/libghostty-vt.dylib
//	<OutputDir>/Contents/Helpers/Swarx Tray.app
func BuildAppBundle(opts BundleOptions) (string, error) {
	if strings.TrimSpace(opts.OutputDir) == "" {
		return "", fmt.Errorf("bundle output directory is required")
	}
	if opts.BundleID == "" {
		opts.BundleID = defaultBundleID
	}
	if opts.AppName == "" {
		opts.AppName = defaultBundleName
	}
	if opts.Version == "" {
		opts.Version = defaultAppVersion
	}
	if opts.BinaryPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve executable path: %w", err)
		}
		opts.BinaryPath = exe
	}
	if opts.GhosttyLibPath == "" {
		libPath, err := terminal.LibraryPath()
		if err != nil {
			return "", fmt.Errorf("resolve libghostty-vt path: %w", err)
		}
		opts.GhosttyLibPath = libPath
	}

	appDir := opts.OutputDir
	if !strings.HasSuffix(appDir, ".app") {
		appDir += ".app"
	}
	contentsDir := filepath.Join(appDir, "Contents")
	macosDir := filepath.Join(contentsDir, "MacOS")
	resDir := filepath.Join(contentsDir, "Resources")

	for _, dir := range []string{macosDir, resDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("create bundle dir %s: %w", dir, err)
		}
	}

	execDst := filepath.Join(macosDir, defaultExecName)
	if err := copyFile(opts.BinaryPath, execDst, 0o755); err != nil {
		return "", fmt.Errorf("copy binary into bundle: %w", err)
	}

	libName := filepath.Base(opts.GhosttyLibPath)
	if libName == "" || libName == "." {
		libName = "libghostty-vt.dylib"
	}
	libDst := filepath.Join(resDir, libName)
	if err := copyFile(opts.GhosttyLibPath, libDst, 0o755); err != nil {
		return "", fmt.Errorf("copy libghostty-vt into bundle resources: %w", err)
	}

	iconName := defaultIconFileName
	if strings.TrimSpace(opts.IconPath) != "" {
		iconName = filepath.Base(opts.IconPath)
		if iconName == "" || iconName == "." || iconName == string(filepath.Separator) {
			return "", fmt.Errorf("invalid icon path %q", opts.IconPath)
		}
		if err := copyFile(opts.IconPath, filepath.Join(resDir, iconName), 0o644); err != nil {
			return "", fmt.Errorf("copy app icon into bundle resources: %w", err)
		}
	} else {
		if len(embeddedAppIconICNS) == 0 {
			return "", fmt.Errorf("embedded app icon is empty")
		}
		if err := os.WriteFile(filepath.Join(resDir, iconName), embeddedAppIconICNS, 0o644); err != nil {
			return "", fmt.Errorf("write embedded app icon into bundle resources: %w", err)
		}
	}

	plist := renderInfoPlist(opts.BundleID, opts.AppName, defaultExecName, opts.Version, iconName, false)
	plistPath := filepath.Join(contentsDir, "Info.plist")
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return "", fmt.Errorf("write Info.plist: %w", err)
	}
	if err := buildTrayBundle(appDir, opts, iconName, filepath.Join(resDir, iconName)); err != nil {
		return "", err
	}
	return appDir, nil
}

func buildTrayBundle(workbenchBundle string, opts BundleOptions, iconName, iconSrc string) error {
	trayBundle := desktop.TrayBundlePath(workbenchBundle)
	executable := desktop.TrayExecutablePath(workbenchBundle)
	trayResDir := filepath.Join(trayBundle, "Contents", "Resources")
	for _, dir := range []string{filepath.Dir(executable), trayResDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create tray bundle directory: %w", err)
		}
	}
	if err := copyFile(opts.BinaryPath, executable, 0o755); err != nil {
		return fmt.Errorf("copy binary into tray bundle: %w", err)
	}
	if err := copyFile(iconSrc, filepath.Join(trayResDir, iconName), 0o644); err != nil {
		return fmt.Errorf("copy app icon into tray bundle resources: %w", err)
	}
	plist := renderInfoPlist(opts.BundleID+".tray", desktop.TrayAppName, filepath.Base(executable), opts.Version, iconName, true)
	plistPath := filepath.Join(trayBundle, "Contents", "Info.plist")
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return fmt.Errorf("write tray bundle Info.plist: %w", err)
	}
	return nil
}

func renderInfoPlist(bundleID, appName, execName, version, iconFile string, agent bool) string {
	esc := func(s string) string {
		r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		return r.Replace(s)
	}
	var extraKeys strings.Builder
	if iconFile != "" {
		fmt.Fprintf(&extraKeys, "\t<key>CFBundleIconFile</key>\n\t<string>%s</string>\n", esc(iconFile))
	}
	if agent {
		extraKeys.WriteString("\t<key>LSUIElement</key>\n\t<true/>\n")
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>zh_CN</string>
	<key>CFBundleDisplayName</key>
	<string>%s</string>
	<key>CFBundleExecutable</key>
	<string>%s</string>
	<key>CFBundleIdentifier</key>
	<string>%s</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>%s</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>%s</string>
	<key>CFBundleVersion</key>
	<string>%s</string>
	<key>LSMinimumSystemVersion</key>
	<string>13.0</string>
	<key>NSHighResolutionCapable</key>
	<true/>
%s</dict>
</plist>
`, esc(appName), esc(execName), esc(bundleID), esc(appName), esc(version), esc(version), extraKeys.String())
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
