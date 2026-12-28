package personalipc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/codex2api/internal/personaltest"
)

func testPrivateFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.key")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := personaltest.Restrict(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPersonalOAuthSecretPermissions(t *testing.T) {
	path := testPrivateFile(t)
	if data, err := ReadSecret(path); err != nil || string(data) != "fixture" {
		t.Fatal("protected fixture rejected", err)
	}
	expectDeny := func(name string) {
		if data, err := ReadSecret(name); len(data) != 0 || !errors.Is(err, ErrChannel) {
			t.Fatal("unsafe secret accepted or diagnostic leaked")
		}
	}
	expectDeny(filepath.Dir(path))
	expectDeny(path + ".missing")
	link := path + ".link"
	if err := os.Symlink(path, link); err == nil {
		expectDeny(link)
	}
	for _, data := range [][]byte{nil, make([]byte, Limit+1)} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		expectDeny(path)
	}
}
