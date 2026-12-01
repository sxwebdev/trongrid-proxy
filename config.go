package main

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	defaultURL = "https://api.trongrid.io"
	defaultRPS = 10
)

// Config is the content of the config file.
type Config struct {
	Keys []string `yaml:"keys"`
	// URL is the TronGrid endpoint.
	URL string `yaml:"url,omitempty"`
	// RPS limits the request rate of one key.
	RPS int `yaml:"rps,omitempty"`
}

// defaultConfigPath is ~/.config/trongrid-proxy/config.yaml on every OS.
func defaultConfigPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) { // the XDG spec says to ignore relative values
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "trongrid-proxy", "config.yaml"), nil
}

// loadConfig reads the config; a missing file is an empty config.
func loadConfig(path string) (Config, error) {
	var cfg Config

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return cfg, err
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, errorf(kindUsage, "config %s: %s", path, err)
	}

	if cfg.RPS < 0 {
		return cfg, errorf(kindUsage, "config %s: rps must be positive", path)
	}

	cfg.Keys, err = addKeys(nil, cfg.Keys)
	if err != nil {
		return cfg, errorf(kindUsage, "config %s: %s", path, err)
	}
	return cfg, nil
}

// saveConfig replaces the file atomically, readable only by its owner.
func saveConfig(path string, cfg Config) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".config-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// backupConfig keeps the current file next to itself, as *.bak.
func backupConfig(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	backup := path + ".bak"
	if err := os.Remove(backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return backup, os.WriteFile(backup, data, 0o600)
}

// addKeys appends the new keys to keys, skipping blanks and duplicates.
func addKeys(keys, added []string) ([]string, error) {
	for _, key := range added {
		key = strings.TrimSpace(key)
		if key == "" || slices.Contains(keys, key) {
			continue
		}
		// A key travels in an HTTP header.
		if strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return nil, errorf(kindUsage, "key %s contains characters that a key cannot have", maskKey(key))
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// maskKey keeps a key recognizable without revealing it.
func maskKey(key string) string {
	if len(key) < 16 {
		return "****"
	}
	return key[:4] + "…" + key[len(key)-4:]
}

// baseURL picks the endpoint and checks it.
func baseURL(override, configured string) (string, error) {
	raw := strings.TrimRight(cmp.Or(override, configured, defaultURL), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errorf(kindUsage, "invalid url %q", raw)
	}
	return raw, nil
}
