package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDefaultConfigPath(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	for xdg, want := range map[string]string{
		"":         "/home/u/.config/trongrid-proxy/config.yaml",
		"relative": "/home/u/.config/trongrid-proxy/config.yaml",
		"/xdg":     "/xdg/trongrid-proxy/config.yaml",
	} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if got, err := defaultConfigPath(); err != nil || got != want {
			t.Errorf("XDG_CONFIG_HOME=%q: got %q, %v, want %q", xdg, got, err, want)
		}
	}
}

func TestConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "config.yaml")
	if cfg, err := loadConfig(path); err != nil || len(cfg.Keys) != 0 {
		t.Fatalf("missing file: got %v, %v", cfg, err)
	}

	want := Config{Keys: []string{"a", "b"}, URL: "https://nile.trongrid.io", RPS: 5}
	if err := saveConfig(path, want); err != nil {
		t.Fatal(err)
	}
	if got, err := loadConfig(path); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode())
	}
}

func TestSaveConfigKeepsSymlink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "real.yaml"), filepath.Join(dir, "link.yaml")
	if err := saveConfig(target, Config{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(link, Config{Keys: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadConfig(target); err != nil || len(cfg.Keys) != 1 {
		t.Errorf("the target was not updated: %v, %v", cfg, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced by a file")
	}
}

func TestLoadConfigRejects(t *testing.T) {
	for _, body := range []string{"key: [a]", "keys: {", "rps: -1", "keys: ['a b']", "keys: [\"a\\nb\"]"} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); kindOf(err) != kindUsage {
			t.Errorf("%q: got %v, want a usage error", body, err)
		}
	}
	if _, err := loadConfig(t.TempDir()); err == nil {
		t.Error("a directory was read as a config")
	}
}

func TestAddKeys(t *testing.T) {
	got, err := addKeys([]string{"a"}, []string{" b ", "", "a", "b", "c"})
	if want := []string{"a", "b", "c"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

func TestBaseURL(t *testing.T) {
	for in, want := range map[string]string{
		"": defaultURL, "https://nile.trongrid.io/": "https://nile.trongrid.io", "http://127.0.0.1:1": "http://127.0.0.1:1",
		"nile.trongrid.io": "", "ftp://x": "", "https://u:p@x": "", "https://x?a=1": "", "https://x#f": "", "https://": "",
	} {
		got, err := baseURL("", in)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%q: got %q, %v, want %q", in, got, err, want)
		}
	}
	if got, _ := baseURL("https://flag", "https://config"); got != "https://flag" {
		t.Errorf("the flag does not win: %s", got)
	}
}
