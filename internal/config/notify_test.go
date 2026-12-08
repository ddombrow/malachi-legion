package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNotifyCommandConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LEGION_HOME", home)

	raw := `{"notifyCommand": "notify-send \"legion\" \"$LEGION_NEED: $LEGION_TITLE\""}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := `notify-send "legion" "$LEGION_NEED: $LEGION_TITLE"`
	if cfg.NotifyCommand != want {
		t.Fatalf("NotifyCommand = %q, want %q", cfg.NotifyCommand, want)
	}

	// Empty NotifyCommand is omitted when marshaling.
	def := Default()
	b, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "notifyCommand") {
		t.Fatalf("empty NotifyCommand should be omitted in JSON: %s", b)
	}
}
