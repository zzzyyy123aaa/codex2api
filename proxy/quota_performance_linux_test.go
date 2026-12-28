package proxy

import (
	"context"

	"golang.org/x/sys/unix"
)

func quotaPerformanceFreeBytes(_ context.Context, path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Exclude blocks reserved for the superuser.
	return st.Bavail * uint64(st.Bsize), nil
}
