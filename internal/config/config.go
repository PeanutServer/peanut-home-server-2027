// Package config loads and saves the Peanut server configuration
// (/etc/peanut/peanut.toml).
package config

import (
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// Config is the Peanut server configuration (/etc/peanut/peanut.toml).
type Config struct {
	Listen        string  `toml:"listen"`
	DataDir       string  `toml:"data_dir"`
	Hostname      string  `toml:"hostname"`
	TLS           *bool   `toml:"tls"`
	HighWaterMark float64 `toml:"high_water_mark"`
	// SQLiteJournalMode overrides the auto-detected journal mode
	// ("" = auto: WAL on local disks, rollback journal on network or
	// user-space mounts). See internal/fsinfo.
	SQLiteJournalMode string `toml:"sqlite_journal_mode"`
	// ShellName is the admin-facing name of this Shell. Empty until the
	// web wizard runs (fresh installs are thin: the wizard names the
	// Shell); an empty value falls back to the product default.
	ShellName string `toml:"shell_name"`
	// AdminUser/AdminHash hold the dashboard admin login (PBKDF2 hash,
	// see internal/auth). Both empty = admin not configured (the wizard
	// creates it).
	AdminUser string `toml:"admin_user"`
	AdminHash string `toml:"admin_hash"`
	// PairingCode is the D9 admin pairing code: a browser exchanges it
	// for a client cert (POST /api/pairing). Minted by the setup wizard;
	// re-shown or rotated from Settings.
	PairingCode string `toml:"pairing_code"`
	// Pool is where backup data lives. Empty = BLANK: a fresh install has
	// no pool yet and the web wizard picks one (a local folder or a
	// mapped network drive). Pre-wizard configs (the pool used to be
	// data_dir) are migrated in normalize: an existing <data_dir>/store
	// is adopted as the pool.
	Pool string `toml:"pool"`
	// HelperPath is the privileged helper binary (poolctl) the wizard
	// invokes for root-only ops (mapping a network drive, prepping a
	// pool). The daemon runs it through a NOPASSWD sudoers entry.
	HelperPath string `toml:"helper_path"`
	// Beacon turns the LAN presence beacon on (UDP broadcast so client
	// installs find the Shell without a subnet scan).
	Beacon bool `toml:"beacon"`
	// BeaconPort is the beacon's UDP port.
	BeaconPort int `toml:"beacon_port"`
	// RedirectAddr is the plain-HTTP listener that bounces http://
	// traffic to the TLS dashboard (e.g. ":80"). "none"/"off" or an
	// empty-after-normalize value disables it.
	RedirectAddr string `toml:"redirect_addr"`
}

func Default() *Config {
	// HTTP on the LAN is the default (v0.5.0): the cert/pairing
	// dance was too much friction for a home appliance. tls = true in
	// the config re-enables HTTPS + the mTLS pairing flow.
	tls := false
	return &Config{
		Listen:        ":9465",
		DataDir:       "/var/lib/peanut",
		Hostname:      "peanut-server",
		TLS:           &tls,
		HighWaterMark: 0.9,
		HelperPath:    "/opt/peanut/poolctl",
		Beacon:        true,
		RedirectAddr:  ":80",
		BeaconPort:    9466,
	}
}

// PoolSet reports whether a storage pool is configured.
func (c *Config) PoolSet() bool { return c.Pool != "" }

// SetupComplete reports whether the web wizard has finished: an admin
// login exists and a storage pool is set.
func (c *Config) SetupComplete() bool { return c.AdminHash != "" && c.PoolSet() }

// Load reads the config file if present; missing file yields defaults.
// Existing values in the file override defaults.
func Load(path string) (*Config, error) {
	c := Default()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c.normalize(), nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := toml.Decode(string(data), c); err != nil {
		return nil, err
	}
	return c.normalize(), nil
}

// Save writes the config (the web wizard uses it after setup).
func Save(path string, c *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(c)
}

// normalize fills anything the file left unset, and migrates pre-wizard
// configs: when no pool is set but data_dir already holds a store, the
// pool is adopted there (the old single-directory layout).
func (c *Config) normalize() *Config {
	d := Default()
	if c.Listen == "" {
		c.Listen = d.Listen
	}
	if c.DataDir == "" {
		c.DataDir = d.DataDir
	}
	if c.Hostname == "" {
		h, herr := os.Hostname()
		if herr != nil || h == "" {
			c.Hostname = d.Hostname
		} else {
			c.Hostname = h
		}
	}
	if c.TLS == nil {
		t := false
		c.TLS = &t
	}
	if c.HighWaterMark <= 0 {
		c.HighWaterMark = d.HighWaterMark
	}
	if c.RedirectAddr == "" {
		c.RedirectAddr = d.RedirectAddr
	}
	if c.RedirectAddr == "none" || c.RedirectAddr == "off" {
		c.RedirectAddr = ""
	}
	if c.ShellName == "" {
		c.ShellName = "PeanutServer2027"
	}
	if c.Pool == "" {
		if fi, err := os.Stat(filepath.Join(c.DataDir, "store")); err == nil && fi.IsDir() {
			c.Pool = c.DataDir
		}
	}
	if c.HelperPath == "" {
		c.HelperPath = d.HelperPath
	}
	if c.BeaconPort <= 0 {
		c.BeaconPort = d.BeaconPort
	}
	return c
}

func (c *Config) CertsDir() string { return c.DataDir + "/certs" }
func (c *Config) MetaPath() string { return c.DataDir + "/meta.sqlite" }
func (c *Config) WorkDir() string  { return c.DataDir + "/work" }
func (c *Config) Version() string  { return "0.5.0" }

// Build info stamped by install.sh via -ldflags -X (see its build
// step). "unknown" when the binary was built outside a git checkout.
var (
	buildCommit = "unknown"
	buildDir    = ""
)

func (c *Config) CommitSHA() string { return buildCommit }
func (c *Config) BuildDir() string  { return buildDir }
