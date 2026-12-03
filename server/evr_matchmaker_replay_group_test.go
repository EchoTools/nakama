package server

import (
	"os"
	"testing"
	"time"
)

// EvrMatchmakerFn captures one state per guild per cycle. Two guilds in the same
// second and mode must not write the same file.
func TestSaveMatchmakerState_GuildsInSameSecondKeepSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	for _, g := range []string{"guild-a", "guild-b"} {
		if _, err := SaveMatchmakerState(&MatchmakerState{Timestamp: ts, Mode: "echo_combat", GroupID: g}, dir); err != nil {
			t.Fatalf("save %s: %v", g, err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Errorf("expected 2 state files, got %d", len(files))
	}
}
