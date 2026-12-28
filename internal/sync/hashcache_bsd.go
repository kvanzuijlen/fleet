//go:build darwin || freebsd || openbsd || netbsd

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
	if st.Dev >= 0 {
		dev = uint64(st.Dev)
	}
	return dev, st.Ino, st.Ctimespec.Nano(), true
}
