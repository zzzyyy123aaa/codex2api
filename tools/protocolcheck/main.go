// Command protocolcheck runs two independent, read-only Go test overlays.
// It never adds the reference module to the gateway dependency graph.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const reference = "6a39352e3877376fc2b833503d34a0217c18b3e4"
const toolchain = "go1.26.12"

type observation struct {
	ID          string
	Rejected    bool
	Diagnostics []string
	Outputs     []json.RawMessage
}

func main() {
	root := flag.String("reference", "", "clean pinned New API checkout (optional for local checks)")
	cache := flag.String("relay-cache", "", "offline module cache for RelayKit only")
	update := flag.Bool("write", false, "regenerate REPORT.md after inspecting a paired run")
	flag.Parse()
	if err := run(*root, *cache, *update); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(root, cache string, update bool) error {
	if runtime.Version() != toolchain {
		return fmt.Errorf("expected %s, got %s", toolchain, runtime.Version())
	}
	if root == "" && update {
		return errors.New("-write requires a paired run")
	}
	if root != "" {
		if err := verifyRef(root); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp("", "protocol-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cases := samples()
	input, err := json.Marshal(cases)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "cases.json"), input, 0600); err != nil {
		return err
	}
	local, err := probe(dir, "local", "../..", "proxy", "", cases)
	if err != nil {
		return err
	}
	issues := 0
	for i, c := range cases {
		if reason := check(c, local[i]); reason != "" {
			fmt.Printf("%s: %s\n", c.ID, reason)
			issues++
		}
	}
	fmt.Printf("%s %s  cases=%d local contract violations=%d\n", fixtureVersion, toolchain, len(cases), issues)
	if root != "" {
		other, err := probe(dir, "relay", filepath.Join(root, "relaykit"), "relayconvert", cache, cases)
		if err != nil {
			return err
		}
		if err = verifyRef(root); err != nil {
			return err
		}
		report := render(cases, local, other, fmt.Sprintf("%x", sha256.Sum256(input)))
		if issues != 0 {
			fmt.Print(report)
			return errors.New("local contract failed; refusing to update baseline")
		}
		if update {
			return os.WriteFile("REPORT.md", []byte(report), 0644)
		}
		old, err := os.ReadFile("REPORT.md")
		if err != nil || strings.ReplaceAll(string(old), "\r\n", "\n") != report {
			fmt.Print(report)
			return errors.New("comparison drift; inspect the differences before -write")
		}
		fmt.Println("paired results match REPORT.md")
	}
	if issues != 0 {
		return errors.New("local contract failed")
	}
	return nil
}

func verifyRef(root string) error {
	for _, q := range []struct {
		args []string
		want string
	}{
		{[]string{"rev-parse", "HEAD"}, reference},
		{[]string{"status", "--porcelain", "--untracked-files=all", "--", "relaykit"}, ""},
	} {
		cmd := exec.Command("git", q.args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		data, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(data)) != q.want {
			return fmt.Errorf("expected clean relaykit at %s", reference)
		}
	}
	return nil
}

func probe(dir, name, root, pkg, cache string, cases []sample) ([]observation, error) {
	src, err := filepath.Abs(filepath.Join("probes", name+"_test.go.txt"))
	if err != nil {
		return nil, err
	}
	dst, err := filepath.Abs(filepath.Join(root, pkg, "codex_compare_test.go"))
	if err != nil {
		return nil, err
	}
	if _, err = os.Stat(dst); !os.IsNotExist(err) {
		return nil, errors.New("probe would shadow a source file")
	}
	mapping, err := json.Marshal(map[string]any{"Replace": map[string]string{dst: src}})
	if err != nil {
		return nil, err
	}
	overlay := filepath.Join(dir, name+"-overlay.json")
	if err = os.WriteFile(overlay, mapping, 0600); err != nil {
		return nil, err
	}
	out := filepath.Join(dir, name+".json")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-mod=readonly", "-count=1", "-p", "1", "-overlay", overlay, "-run", "^TestProtocolProbe$", "./"+pkg)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOFLAGS=",
		"CODEX_COMPARE_INPUT="+filepath.Join(dir, "cases.json"), "CODEX_COMPARE_OUTPUT="+out)
	if cache != "" {
		abs, err := filepath.Abs(cache)
		if err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "GOMODCACHE="+abs)
	}
	if log, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%s probe: %w\n%s", name, err, log)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("%s probe output: %w", name, err)
	}
	var rows []observation
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&rows); err != nil || len(rows) != len(cases) {
		return nil, fmt.Errorf("%s invalid probe output: %v", name, err)
	}
	for i, r := range rows {
		if r.ID != cases[i].ID {
			return nil, fmt.Errorf("%s unexpected case order", name)
		}
	}
	return rows, nil
}
