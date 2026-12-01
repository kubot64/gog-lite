//go:build !windows

package cmd

import (
	"fmt"
	"os"
)

func openPinnedExportTemp(*os.File, string) (exportTemp, error) {
	return nil, fmt.Errorf("native export file pinning is unavailable on this platform")
}
