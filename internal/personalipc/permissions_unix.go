//go:build unix

package personalipc

import (
	"os"
	"syscall"
)

func privateSecret(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && (info.Mode() == 0400 || info.Mode() == 0600)
}
