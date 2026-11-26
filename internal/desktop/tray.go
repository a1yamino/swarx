package desktop

import "path/filepath"

const TrayAppName = "Swarx Tray"

// TrayBundlePath returns the menu bar app nested inside the workbench bundle.
func TrayBundlePath(workbenchBundle string) string {
	return filepath.Join(workbenchBundle, "Contents", "Helpers", TrayAppName+".app")
}

// TrayExecutablePath returns the executable inside the menu bar app.
func TrayExecutablePath(workbenchBundle string) string {
	return filepath.Join(TrayBundlePath(workbenchBundle), "Contents", "MacOS", "swarx-gui")
}
