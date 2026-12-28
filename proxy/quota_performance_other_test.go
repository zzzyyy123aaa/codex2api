//go:build !linux && !windows

package proxy

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func quotaPerformanceFreeBytes(ctx context.Context, path string) (uint64, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	out, err := exec.CommandContext(ctx, "df", "-Pk", path).Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if err != nil || len(fields) < 6 {
		return 0, fmt.Errorf("invalid disk report")
	}
	kib, err := strconv.ParseUint(fields[3], 10, 54)
	return kib * 1024, err
}
