//go:build linux

package sync

import (
	"io/fs"
	"syscall"
)

func unixFileIdentity(info fs.FileInfo) (dev, ino uint64, ctimeNano int64, ok bool) {
	st, valid := info.Sys().(*syscall.Stat_t)
	if !valid || st == nil {
		return 0, 0, 0, false
	}
	return st.Dev, st.Ino, st.Ctim.Nano(), true
}
