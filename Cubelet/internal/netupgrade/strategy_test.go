package netupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStartupStrategy(t *testing.T) {
	t.Setenv("CUBELET_DEPLOYED_IN_BIG_POD", "true")
	t.Setenv("CUBE_UPGRADE_STRATEGY", StrategyPauseResume)
	if err := RunGate(StrategyPauseResume, "invalid-device"); err != nil || StartupHookFromEnv() != nil {
		t.Fatalf("pause-resume must not install or remove a gate: %v", err)
	}
	t.Setenv("CUBE_UPGRADE_STRATEGY", "")
	if StartupHookFromEnv() != nil {
		t.Fatal("Big Pod without an explicit strategy must not remove the gate")
	}
	t.Setenv("CUBE_UPGRADE_STRATEGY", StrategyMigrateTap)
	if StartupHookFromEnv() == nil {
		t.Fatal("TAP migration must remove the startup gate")
	}
}

func TestRemoveStaleAnchors(t *testing.T) {
	dir := t.TempDir()
	anchor := filepath.Join(dir, "netns-42")
	lock := filepath.Join(dir, ".lock")
	for _, path := range []string{anchor, lock} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeAnchors(dir, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(anchor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale anchor was not removed: %v", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock was removed: %v", err)
	}
}
