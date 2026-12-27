package config

import (
	"os"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the Peanut server configuration (/etc/peanut/peanut.toml).
type Config struct {
	Listen        string `toml:"listen"`
	DataDir       string `toml:"data_dir"`
	Hostname      string `toml:"hostname"`
	TLS           *bool  `toml:"tls"`
	HighWaterMark float64 `toml:"high_water_mark"`
	// SQLiteJournalMode overrides the auto-detected journal mode
	// ("" = auto: WAL on local disks, rollback journal on network or
	// user-space mounts). See internal/fsinfo.
	SQLiteJournalMode string `toml:"sqlite_journal_mode"`
	// ShellName is the admin-facing name of this Shell (install question 1).
	// Hostname is kept separately for the TLS certificate DNS name.
	ShellName string `toml:"shell_name"`
	// AdminUser/AdminHash hold the dashboard admin login (PBKDF2 hash,
	// see internal/auth). Both empty = admin not configured.
	AdminUser string `toml:"admin_user"`
	AdminHash string `toml:"admin_hash"`
}

func Default() *Config {
	tls := true
	return &Config{
		Listen:        ":9465",
		DataDir:       "/var/lib/peanut",
		Hostname:      "peanut-server",
		TLS:           &tls,
		HighWaterMark: 0.9,
	}
}

// Load reads the config file if present; missing file yields defaults.
// Existing values in the file override defaults.
func Load(path string) (*Config, error) {
	c := Default()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := toml.Decode(string(data), c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = Default().Listen
	}
	if c.DataDir == "" {
		c.DataDir = Default().DataDir
	}
	if c.Hostname == "" {
		h, herr := os.Hostname()
		if herr != nil || h == "" {
			c.Hostname = "peanut-server"
		} else {
			c.Hostname = h
		}
	}
	if c.TLS == nil {
		t := true
		c.TLS = &t
	}
	if c.HighWaterMark <= 0 {
		c.HighWaterMark = 0.9
	}
	if c.ShellName == "" {
		c.ShellName = c.Hostname
	}
	return c, nil
}

func (c *Config) CertsDir() string  { return c.DataDir + "/certs" }
func (c *Config) StoreDir() string  { return c.DataDir + "/store" }
func (c *Config) MetaPath() string  { return c.DataDir + "/meta.sqlite" }
func (c *Config) WorkDir() string   { return c.DataDir + "/work" }
func (c *Config) Version() string   { return "0.1.0" }
var _ = time.Second
