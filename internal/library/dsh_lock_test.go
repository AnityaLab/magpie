package library

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Yetone/magpie#12033 (audit P2-2): sibling writers in internal/library
// (dshPut, dshDel, dshPutHooksRow, dshDelHooksRow) must coordinate on
// <profile>/package.json.lock so concurrent DSH/dshmarket edits are waited
// for and preserved rather than clobbered.
func TestDshLibraryWritesCoordinateOnProfileLock(t *testing.T) {
	setup := func(t *testing.T) (patch, lockPath, hooksFile string) {
		t.Helper()
		h := sandbox(t)
		profileDir := filepath.Join(h, ".dsh", "profiles", "web")
		patch = filepath.Join(profileDir, "cordis.patch.yml")
		lockPath = filepath.Join(profileDir, "package.json.lock")
		hooksFile = filepath.Join(h, ".dsh", "magpie-hooks.json")
		write(t, patch, "# mine\n- id: existing\n  config:\n    a: 1\n")
		return patch, lockPath, hooksFile
	}

	assertWaitsAndPreserves := func(t *testing.T, patch, lockPath, concurrentEntry string, op func() error, wantInPatch, absentInPatch string) {
		t.Helper()
		if err := os.WriteFile(lockPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(started)
			done <- op()
		}()
		<-started

		select {
		case err := <-done:
			t.Fatalf("operation returned while package.json.lock was held (err=%v)", err)
		case <-time.After(120 * time.Millisecond):
		}

		// Simulate concurrent DSH/dshmarket edit while holding the lock.
		cur := read(t, patch)
		write(t, patch, cur+concurrentEntry)
		if err := os.Remove(lockPath); err != nil {
			t.Fatal(err)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("operation failed after lock release: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("operation did not finish after lock release")
		}

		got := read(t, patch)
		if !strings.Contains(got, strings.TrimSpace(concurrentEntry)) {
			t.Fatalf("concurrent edit lost:\n%s", got)
		}
		if wantInPatch != "" && !strings.Contains(got, wantInPatch) {
			t.Fatalf("missing %q:\n%s", wantInPatch, got)
		}
		if absentInPatch != "" && strings.Contains(got, absentInPatch) {
			t.Fatalf("unexpected %q remained:\n%s", absentInPatch, got)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("package.json.lock left behind: %v", err)
		}
	}

	t.Run("dshPut and dshDel", func(t *testing.T) {
		patch, lockPath, _ := setup(t)
		srv := ordered{{k: "serverName", v: "fs"}, {k: "transport", v: "stdio"}, {k: "command", v: "npx"}}
		assertWaitsAndPreserves(t, patch, lockPath, "- id: dshmarket-put\n  config:\n    v: 1\n", func() error {
			f := &mcpFile{Path: patch, Format: fmtDsh}
			return f.putEntry(&Server{Name: "fs"}, srv)
		}, "id: magpie-mcp-fs", "")

		assertWaitsAndPreserves(t, patch, lockPath, "- id: dshmarket-del\n  config:\n    v: 2\n", func() error {
			f := &mcpFile{Path: patch, Format: fmtDsh}
			return f.del("fs")
		}, "- id: dshmarket-put", "id: magpie-mcp-fs")
	})

	t.Run("dshPutHooksRow and dshDelHooksRow", func(t *testing.T) {
		patch, lockPath, hooksFile := setup(t)
		keep := func(string) error { return nil }
		assertWaitsAndPreserves(t, patch, lockPath, "- id: dshmarket-hook-put\n  config:\n    v: 1\n", func() error {
			return dshPutHooksRow(patch, hooksFile, keep)
		}, "id: magpie-hooks", "")

		assertWaitsAndPreserves(t, patch, lockPath, "- id: dshmarket-hook-del\n  config:\n    v: 2\n", func() error {
			return dshDelHooksRow(patch, hooksFile, keep)
		}, "- id: dshmarket-hook-put", "id: magpie-hooks")
	})
}
