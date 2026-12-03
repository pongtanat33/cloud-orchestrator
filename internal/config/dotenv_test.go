package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if _, err := LoadDotEnv(path); err != nil {
		t.Errorf("missing file: %v", err)
	}
	want := map[string]string{
		"DE_URL": "postgresql://u:a=b=c#d@h:5432/db", "DE_EMPTY": "", "DE_QUOTED": "x # y", "DE_COMMENT": "model",
		"DE_TWICE": "second", "DE_SET": "from environment",
	}
	for name := range want {
		t.Setenv(name, "") // restores the variable after the test
		os.Unsetenv(name)
	}
	t.Setenv("DE_SET", "from environment")
	file := "# comment\r\nDE_URL=postgresql://u:a=b=c#d@h:5432/db\r\n\nDE_EMPTY=\nexport DE_QUOTED=\"x # y\"\n" +
		"DE_COMMENT=model   # note\nDE_TWICE=first\nDE_TWICE=second\nDE_SET=from file\n"
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if ignored, err := LoadDotEnv(path); err != nil || len(ignored) != 1 || ignored[0] != "DE_SET" {
		t.Fatalf("ignored = %v, %v", ignored, err)
	}
	for name, v := range want {
		if got := os.Getenv(name); got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
	if err := os.WriteFile(path, []byte("oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDotEnv(path); err == nil {
		t.Error("malformed line accepted")
	}
}
