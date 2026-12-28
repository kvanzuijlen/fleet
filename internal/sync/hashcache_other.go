//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd

package sync

import "io/fs"

func unixFileIdentity(_ fs.FileInfo) (dev, ino uint64, ctimeNano int64, ok bool) {
	return 0, 0, 0, false
}
