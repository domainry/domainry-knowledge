//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package documentstorage

import "golang.org/x/sys/unix"

func filesystemCapacity(path string) (int64, int64, error) {
	var value unix.Statfs_t
	if err := unix.Statfs(path, &value); err != nil {
		return 0, 0, err
	}
	blockSize := int64(value.Bsize)
	limit := int64(value.Blocks) * blockSize
	available := int64(value.Bavail) * blockSize
	return limit - available, limit, nil
}
