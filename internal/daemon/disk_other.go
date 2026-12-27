//go:build !unix

package daemon

func availableDiskBytes(string) (uint64, bool) {
	return 0, false
}
