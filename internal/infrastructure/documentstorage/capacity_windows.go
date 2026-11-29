//go:build windows

package documentstorage

import "fmt"

func filesystemCapacity(string) (int64, int64, error) {
	return 0, 0, fmt.Errorf("filesystem capacity is unavailable")
}
