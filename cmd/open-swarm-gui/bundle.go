package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/plugins/terminal"
)

const (
	defaultBundleID   = "io.openswarm.workbench"
	defaultBundleName = "Open Swarm"
	defaultExecName   = "open-swarm-gui"
	defaultAppVersion = "0.1.0"
)

// BundleOptions configures generating a minimal macOS .app bundle containing
// Info.plist (with CFBundleIdentifier so UNUserNotificationCenter is enabled)
// and libghostty-vt.dylib inside Contents/Resources/.
type BundleOptions struct {
	OutputDir      string
	BinaryPath     string
	GhosttyLibPath string
	BundleID       string
	AppName        string
	Version        string
}

// BuildAppBundle assembles a minimal macOS .app bundle directory layout:
//
//	<OutputDir>/Contents/Info.plist
//	<OutputDir>/Contents/MacOS/open-swarm-gui
//	<OutputDir>/Contents/Resources/libghostty-vt.dylib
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

	plist := renderInfoPlist(opts.BundleID, opts.AppName, defaultExecName, opts.Version)
	plistPath := filepath.Join(contentsDir, "Info.plist")
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return "", fmt.Errorf("write Info.plist: %w", err)
	}
	return appDir, nil
}

func renderInfoPlist(bundleID, appName, execName, version string) string {
	esc := func(s string) string {
		r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		return r.Replace(s)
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
</dict>
</plist>
`, esc(appName), esc(execName), esc(bundleID), esc(appName), esc(version), esc(version))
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
