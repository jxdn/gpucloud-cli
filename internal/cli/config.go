package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Config is what hubctl login saves (doc 10 §12, doc 11 §2.5): the hub, how
// to reach it, and the API token. The file holds a secret, so it is written
// with mode 0600 in a 0700 directory.
type Config struct {
	Hub       string `json:"hub"`
	CAFile    string `json:"caFile,omitempty"`
	ProxyURL  string `json:"proxyUrl,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Username  string `json:"username,omitempty"`
	Token     string `json:"token,omitempty"`
	TokenID   string `json:"tokenId,omitempty"`
	TokenName string `json:"tokenName,omitempty"`
}

// defaultConfigPath is $HUBCTL_CONFIG, else $XDG_CONFIG_HOME/hubctl/config.json,
// else ~/.config/hubctl/config.json (doc 10 §12).
func defaultConfigPath(getenv func(string) string) (string, error) {
	if p := getenv("HUBCTL_CONFIG"); p != "" {
		return p, nil
	}
	if d := getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "hubctl", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory for the hubctl config: %w", err)
	}
	return filepath.Join(home, ".config", "hubctl", "config.json"), nil
}

// loadConfig reads the config file. A missing file is an empty config.
func loadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("read hubctl config: %w", err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("read hubctl config %s: %w", path, err)
	}
	return c, nil
}

// saveConfig writes c atomically: a 0600 temp file in the same directory,
// renamed over the old file, so the token is never readable by others, not
// even for a moment, and a crash never leaves half a file.
func saveConfig(path string, c Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create hubctl config directory: %w", err)
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("encode hubctl config: %w", err)
	}
	f, err := os.CreateTemp(dir, ".config-*.json") // CreateTemp uses mode 0600
	if err != nil {
		return fmt.Errorf("write hubctl config: %w", err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // no-op after a successful rename
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("write hubctl config: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("write hubctl config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write hubctl config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write hubctl config: %w", err)
	}
	return nil
}

// deleteConfig removes the config file. A missing file is not an error.
func deleteConfig(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete hubctl config: %w", err)
	}
	return nil
}
