//go:build windows

package main

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func platformFreeDiskSpace(dir string) (int64, bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, false
	}
	root := filepath.VolumeName(abs) + `\`
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, false
	}
	var freeAvailable, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(rootPtr, &freeAvailable, &total, &totalFree); err != nil {
		return 0, false
	}
	return int64(freeAvailable), true
}
