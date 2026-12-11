package library

import (
	"fmt"
	"os"
	"syscall"

	"github.com/Nomadcxx/plex2jellyfin/internal/mounts"
)

// Drive is the filesystem behind a library root. Two roots on the same
// filesystem share a Device.
type Drive struct {
	Device uint64
	Total  int64
	Free   int64
}

// FillAfter is the drive's fill percentage once add more bytes land on it.
func (d Drive) FillAfter(add int64) float64 {
	return float64(d.Total-d.Free+add) / float64(d.Total) * 100
}

type DriveStatFunc func(path string) (Drive, error)

// StatDrive reports the drive holding path, refusing unmounted fstab roots.
// Sizes follow df: Total is used plus available, so the fill percentage
// matches df's Use% whichever user runs the process.
func StatDrive(path string) (Drive, error) {
	if err := mounts.Check(path); err != nil {
		return Drive{}, err
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return Drive{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return Drive{}, err
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Drive{}, fmt.Errorf("no device id for %s", path)
	}
	bsize := int64(stat.Bsize)
	free := int64(stat.Bavail) * bsize
	total := int64(stat.Blocks-stat.Bfree)*bsize + free
	if total <= 0 {
		return Drive{}, fmt.Errorf("filesystem at %s reports zero size", path)
	}
	return Drive{Device: uint64(sys.Dev), Total: total, Free: free}, nil
}
