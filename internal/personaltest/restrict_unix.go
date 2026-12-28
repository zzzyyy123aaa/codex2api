//go:build !windows

// Package personaltest secures temporary test fixtures.
package personaltest

import "os"

// Restrict sets mode 0600 on a newly created temporary test fixture.
func Restrict(path string) error { return os.Chmod(path, 0600) }
