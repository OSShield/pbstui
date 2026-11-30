// Command pbstui browses Proxmox Backup Server datastores and restores
// archives, files and blobs from snapshots.
package main

import (
	"flag"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
)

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
