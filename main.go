// Command pbstui browses Proxmox Backup Server datastores and restores
// archives, files and blobs from snapshots.
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"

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

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "config file")
	flag.Parse()
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pbstui:", err)
		os.Exit(1)
	}
	if _, err := tea.NewProgram(newApp(*cfgPath, cfg)).Run(); err != nil {
		fmt.Fprintln(os.Stderr, "pbstui:", err)
		os.Exit(1)
	}
}
