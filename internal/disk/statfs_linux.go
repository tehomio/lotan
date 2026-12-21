//go:build linux

package disk

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func statfsPlatform(path string) (MountInfo, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return MountInfo{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return MountInfo{}, fmt.Errorf("stat %s: missing unix stat_t", path)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return MountInfo{}, err
	}
	var bsize uint64
	if fs.Frsize > 0 {
		bsize = uint64(fs.Frsize)
	} else if fs.Bsize > 0 {
		bsize = uint64(fs.Bsize)
	}
	return MountInfo{
		Path:           path,
		Device:         uint64(st.Dev), //nolint:unconvert // Dev width differs per platform
		TotalBytes:     fs.Blocks * bsize,
		AvailBytes:     fs.Bavail * bsize,
		FreeBytes:      fs.Bfree * bsize,
		TotalInodes:    fs.Files,
		FreeInodes:     fs.Ffree,
		InodesMeasured: fs.Files > 0,
	}, nil
}
