//go:build !unix && !windows

package personalipc

import "os"

// Unsupported filesystems cannot prove the identity of the key owner.
func privateSecret(*os.File, os.FileInfo) bool { return false }
