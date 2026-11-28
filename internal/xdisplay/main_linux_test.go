//go:build linux

package xdisplay

// TestMain keeps the suite's nested-display record to itself.
//
// Adoption reads a small file that names the display this machine is running.
// Without this, a test run would write that file and could point a later router
// start at a display the test already stopped.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lamrouter-nested-state-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("LAMROUTER_NESTED_STATE", filepath.Join(dir, "nested-display")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
