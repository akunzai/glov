package broker

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// ServiceName is glov-broker's Windows service name and event log source.
const ServiceName = "glov-broker"

// DataDir holds the broker's VM ID owners and its log; only SYSTEM and
// administrators can open it.
func DataDir() string {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		base = os.Getenv("ProgramData")
	}
	return filepath.Join(base, ServiceName)
}
