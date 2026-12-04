package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain puts a stub tart first on PATH for the whole package run and fails
// the run if anything invoked it.
//
// A unit test that reaches the real tart is not merely impure: list and ports
// run the store's GC against whatever tart answers, and a test that did so on
// 2026-12-04 force-deleted another project's clones. testEnv installs a fake;
// this guard is what notices when some path gets past it.
func TestMain(m *testing.M) {
	os.Exit(runGuarded(m))
}

func runGuarded(m *testing.M) int {
	dir, err := os.MkdirTemp("", "pt-stubtart-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	marker := filepath.Join(dir, "invoked")
	stub := "#!/bin/sh\necho \"$*\" >> '" + marker + "'\necho 'stub tart: unit tests must not reach a real tart' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tart"), []byte(stub), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "TestMain:", err)
		return 1
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		fmt.Fprintln(os.Stderr, "TestMain:", err)
		return 1
	}

	code := m.Run()

	if calls, err := os.ReadFile(marker); err == nil {
		fmt.Fprintf(os.Stderr, "FAIL: a unit test invoked tart from PATH; with the real binary that "+
			"runs GC against the host's real clones and can delete them. Use testEnv (tart.NewFake). "+
			"Invocations:\n%s", calls)
		return 1
	}
	return code
}
