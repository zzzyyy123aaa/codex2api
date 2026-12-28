//go:build unix

package personalipc

import (
	"errors"
	"os"
	"testing"
)

func TestPersonalOAuthSecretModes(t *testing.T) {
	path := testPrivateFile(t)
	for _, mode := range []os.FileMode{0400, 0600, 0700, 0640, 0604, 0644, 0666, 0000} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		data, err := ReadSecret(path)
		if mode == 0400 || mode == 0600 {
			if err != nil || string(data) != "fixture" {
				t.Fatal("owner-only mode denied", mode)
			}
		} else if !errors.Is(err, ErrChannel) || len(data) != 0 {
			t.Fatal("unsafe mode accepted", mode)
		}
	}
}
