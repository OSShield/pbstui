// Command pbstui browses Proxmox Backup Server datastores and restores
// archives, files and blobs from snapshots.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// version is set at release: -ldflags "-X main.version=1.2.3".
var version string

func appVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" { // go install …@v1.2.3
		return bi.Main.Version
	}
	return "dev"
}

// leaveInstallDir moves out of the program's own folder (where a Windows
// Start menu shortcut starts it, read-only Program Files) to the home folder,
// since restores and saves default to the current directory. It reports
// whether it did, i.e. whether pbstui was likely started from a shortcut.
func leaveInstallDir() bool {
	exe, err1 := os.Executable()
	wd, err2 := os.Getwd()
	home, err3 := os.UserHomeDir()
	if err1 != nil || err2 != nil || err3 != nil || !strings.EqualFold(filepath.Dir(exe), filepath.Clean(wd)) {
		return false
	}
	return os.Chdir(home) == nil
}

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "config file")
	flag.Parse()
	*cfgPath, _ = filepath.Abs(*cfgPath) // still relative to where it was started
	fromShortcut := leaveInstallDir()
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, "pbstui:", err)
		if fromShortcut { // the window closes on exit: keep the message readable
			fmt.Fprint(os.Stderr, "Press Enter to close.")
			fmt.Scanln()
		}
		os.Exit(1)
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fail(err)
	}
	if _, err := tea.NewProgram(newApp(*cfgPath, cfg)).Run(); err != nil {
		fail(err)
	}
}
