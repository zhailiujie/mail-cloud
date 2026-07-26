package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Config holds non-sensitive process configuration from config.toml.
type Config struct {
	Listen            string `toml:"listen"`
	DataDir           string `toml:"data_dir"`
	LogLevel          string `toml:"log_level"`
	MasterKeySource   string `toml:"master_key_source"`
	MicrosoftClientID string `toml:"microsoft_client_id"`
}

// Default returns sensible defaults aligned with the architecture doc.
func Default() Config {
	return Config{
		Listen:          "127.0.0.1:8088",
		DataDir:         "./data",
		LogLevel:        "info",
		MasterKeySource: "file",
	}
}

// Load reads and validates a TOML config file.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return cfg, fmt.Errorf("data_dir: %w", err)
	}
	// The path is interpolated into the SQLite file: URI; '?' or '#' would
	// silently truncate it and open a database at the wrong location.
	if strings.ContainsAny(abs, "?#") {
		return cfg, fmt.Errorf("data_dir must not contain '?' or '#': %s", abs)
	}
	cfg.DataDir = abs
	return cfg, nil
}

// Validate checks required fields and ranges.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		return fmt.Errorf("listen must not be empty")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error", "":
	default:
		return fmt.Errorf("invalid log_level: %s", c.LogLevel)
	}
	switch strings.ToLower(c.MasterKeySource) {
	case "file", "env", "":
	default:
		return fmt.Errorf("invalid master_key_source: %s", c.MasterKeySource)
	}
	return nil
}

// EnsureDataDir creates the data directory if missing.
func (c Config) EnsureDataDir() error {
	return os.MkdirAll(c.DataDir, 0o700)
}

// Paths derived from data_dir.
func (c Config) DBPath() string         { return filepath.Join(c.DataDir, "data.db") }
func (c Config) MasterKeyPath() string  { return filepath.Join(c.DataDir, "master.key") }
func (c Config) MasterSaltPath() string { return filepath.Join(c.DataDir, "master.salt") }
func (c Config) LockPath() string       { return filepath.Join(c.DataDir, "instance.lock") }

// WriteExample writes a starter config if missing.
func WriteExample(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := `# mail-cloud 配置

listen = "127.0.0.1:8088"
data_dir = "./data"
log_level = "info"
master_key_source = "file"
microsoft_client_id = ""
`
	return os.WriteFile(path, []byte(content), 0o644)
}
