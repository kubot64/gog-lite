//go:build !darwin && !linux && !windows

package cmd

import (
	"fmt"
	"os"
)

func protectExportDirectory(*os.Root) (*os.File, error) {
	return nil, fmt.Errorf("cannot verify confined output directories on this platform")
}
