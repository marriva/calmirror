// Package config loads calmirror's single configuration file and performs the
// first-run initialisation that makes a container start the only install step:
// it creates the data directory, a config file, and a random admin password.
//
// Loading is strict. A typo in a key would otherwise fall back to a default,
// and calmirror writes to a shared calendar: a wrong interval or time zone shows
// up as duplicated or missing events, not as an error. Unknown keys are
// therefore rejected, and malformed durations are errors rather than defaults.
//
// One setting can come from the environment: CALMIRROR_LISTEN replaces the
// listener from the file when it is set. The file's default stays loopback,
// which is right for a bare-metal run; the container image publishes a port, and
// its compose file sets the variable instead of asking the operator to edit the
// file a first start just wrote.
package config

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/marriva/calmirror/internal/timezone"
)

const (
	defaultListen         = "127.0.0.1:8088"
	defaultLogLines       = 500
	defaultInterval       = 10 * time.Minute
	defaultTimezone       = "Europe/Moscow"
	defaultAfterFailures  = 3
	defaultHeartbeatGrace = 45 * time.Minute

	// The same intervals as written into a generated config, so the file reads
	// like the design example ("10m", not "10m0s").
	defaultIntervalText       = "10m"
	defaultHeartbeatGraceText = "45m"

	// defaultAuthUser is written into a generated config. Load itself does not
	// invent a user, so an operator who writes the auth section keeps it.
	defaultAuthUser = "admin"

	// passwordBytes of randomness become 32 base64url characters: comfortably
	// above the 24-character minimum and safe to paste into a shell.
	passwordBytes = 24

	passwordFileName = "ui.pass"

	// listenEnvVar overrides listen from the environment. Its value is not
	// validated here: RequiresAuth already treats a malformed or non-loopback
	// address as exposed, and Validate then demands a password for it.
	listenEnvVar = "CALMIRROR_LISTEN"

	dirPerm  fs.FileMode = 0o700
	filePerm fs.FileMode = 0o600
)

// Config is the loaded configuration with every default applied.
type Config struct {
	Listen string
	// DataDir holds accounts.json, state.json and status.json. It has no
	// default: writing state into the working directory is never intended.
	DataDir         string
	LogLines        int
	DefaultInterval time.Duration
	Timezone        string
	Auth            Auth
	Notify          Notify
}

// Auth protects the web UI.
type Auth struct {
	User string
	// PasswordFile is read at login time, never at load time; Load only
	// resolves the path. Empty means <data_dir>/ui.pass.
	PasswordFile string
}

// Notify delivers state changes and the deadman heartbeat.
type Notify struct {
	WebhookURL     string
	HeartbeatURL   string
	AfterFailures  int
	HeartbeatGrace time.Duration
}

// fileConfig mirrors config.yaml. Durations stay strings: time.Duration is an
// int64, so YAML would reject "10m", and the file should remain readable by a
// human.
type fileConfig struct {
	Listen          string     `yaml:"listen"`
	DataDir         string     `yaml:"data_dir"`
	LogLines        int        `yaml:"log_lines"`
	DefaultInterval string     `yaml:"default_interval"`
	Timezone        string     `yaml:"timezone"`
	Auth            fileAuth   `yaml:"auth"`
	Notify          fileNotify `yaml:"notify"`
}

type fileAuth struct {
	User         string `yaml:"user"`
	PasswordFile string `yaml:"password_file"`
}

type fileNotify struct {
	WebhookURL     string `yaml:"webhook_url"`
	HeartbeatURL   string `yaml:"heartbeat_url"`
	AfterFailures  int    `yaml:"after_failures"`
	HeartbeatGrace string `yaml:"heartbeat_grace"`
}

// Load reads the YAML config at path and applies the documented defaults to
// every empty field. An empty file is a valid config. A missing file, an
// unknown key or a malformed duration is an error.
//
// CALMIRROR_LISTEN, when set and non-empty, replaces listen from the file: the
// file keeps the loopback default a hand-run process should have, the container
// sets the variable.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config %s: %w", path, err)
	}
	defer f.Close()

	var file fileConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	interval, err := parseDuration("default_interval", file.DefaultInterval, defaultInterval)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	grace, err := parseDuration("notify.heartbeat_grace", file.Notify.HeartbeatGrace, defaultHeartbeatGrace)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}

	cfg := &Config{
		Listen:          cmp.Or(file.Listen, defaultListen),
		DataDir:         file.DataDir,
		LogLines:        cmp.Or(file.LogLines, defaultLogLines),
		DefaultInterval: interval,
		Timezone:        cmp.Or(file.Timezone, defaultTimezone),
		Auth: Auth{
			User:         file.Auth.User,
			PasswordFile: file.Auth.PasswordFile,
		},
		Notify: Notify{
			WebhookURL:     file.Notify.WebhookURL,
			HeartbeatURL:   file.Notify.HeartbeatURL,
			AfterFailures:  cmp.Or(file.Notify.AfterFailures, defaultAfterFailures),
			HeartbeatGrace: grace,
		},
	}
	cfg.Auth.PasswordFile = cmp.Or(cfg.Auth.PasswordFile, filepath.Join(cfg.DataDir, passwordFileName))
	// The environment wins over the file. An empty variable means "the file
	// decides", so an unset CALMIRROR_LISTEN behaves exactly as before.
	if listen := strings.TrimSpace(os.Getenv(listenEnvVar)); listen != "" {
		cfg.Listen = listen
	}
	return cfg, nil
}

func parseDuration(name, raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a duration, use Go syntax such as \"10m\" or \"1h30m\"", name, raw)
	}
	return parsed, nil
}

// InitIfMissing prepares a first run: it creates dataDir with 0700, a config
// file with defaults and a password file holding a fresh random password, both
// 0600. Files that already exist are left untouched, so a second call creates
// nothing.
//
// It returns the generated password only when this call created the password
// file; it never reads an existing one, because the caller prints the password
// to the container log exactly once.
func InitIfMissing(dataDir, path string) (password string, created bool, err error) {
	created, err = ensureDataDir(dataDir)
	if err != nil {
		return "", created, err
	}

	configCreated, err := ensureConfig(path, dataDir)
	if err != nil {
		return "", created, err
	}
	created = created || configCreated

	// The password is created last: whatever fails after this point has not
	// generated a secret that the caller would fail to print.
	passwordPath := filepath.Join(dataDir, passwordFileName)
	password, passwordCreated, err := ensurePassword(passwordPath)
	if err != nil {
		return "", created, err
	}
	return password, created || passwordCreated, nil
}

// ensureDataDir creates dir with 0700 when it is absent and reports whether it
// did. An existing directory keeps its permissions: the operator may have
// chosen a narrower or wider mode deliberately.
func ensureDataDir(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("data_dir %s is not a directory", dir)
		}
		return false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("inspect data_dir %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return false, fmt.Errorf("create data_dir %s: %w", dir, err)
	}
	// MkdirAll applies the process umask; the password file lives here, so the
	// promised 0700 is enforced explicitly.
	if err := os.Chmod(dir, dirPerm); err != nil {
		return false, fmt.Errorf("set mode on data_dir %s: %w", dir, err)
	}
	return true, nil
}

// ensurePassword creates path with a fresh random password unless it already
// exists, and returns the password only when it created it. An existing secret
// is never read: the caller prints a new password exactly once, and rereading
// someone else's password just to log it would leak it again.
func ensurePassword(path string) (password string, created bool, err error) {
	if _, err := os.Stat(path); err == nil {
		return "", false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, fmt.Errorf("inspect password file %s: %w", path, err)
	}

	generated, err := randomPassword()
	if err != nil {
		return "", false, err
	}
	if err := writeFileAtomic(path, []byte(generated), filePerm); err != nil {
		return "", false, fmt.Errorf("create password file %s: %w", path, err)
	}
	return generated, true, nil
}

// ensureConfig writes the default config file when path is absent.
func ensureConfig(path, dataDir string) (bool, error) {
	info, err := os.Stat(path)
	switch {
	case err == nil:
		if info.IsDir() {
			return false, fmt.Errorf("config path %s is a directory", path)
		}
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, fmt.Errorf("inspect config %s: %w", path, err)
	}

	body, err := defaultConfigYAML(dataDir)
	if err != nil {
		return false, err
	}
	if err := writeFileAtomic(path, body, filePerm); err != nil {
		return false, fmt.Errorf("create config %s: %w", path, err)
	}
	return true, nil
}

func defaultConfigYAML(dataDir string) ([]byte, error) {
	file := fileConfig{
		Listen:          defaultListen,
		DataDir:         dataDir,
		LogLines:        defaultLogLines,
		DefaultInterval: defaultIntervalText,
		Timezone:        defaultTimezone,
		Auth: fileAuth{
			User:         defaultAuthUser,
			PasswordFile: filepath.Join(dataDir, passwordFileName),
		},
		Notify: fileNotify{
			AfterFailures:  defaultAfterFailures,
			HeartbeatGrace: defaultHeartbeatGraceText,
		},
	}
	body, err := yaml.Marshal(file)
	if err != nil {
		return nil, fmt.Errorf("render default config: %w", err)
	}
	header := "# calmirror configuration, created on first run. Edit and restart.\n" +
		"#\n" +
		"# listen defaults to loopback; binding another host requires a password in\n" +
		"# auth.password_file (calmirror --init creates one). notify.webhook_url\n" +
		"# receives state changes, notify.heartbeat_url is a deadman switch.\n"
	return append([]byte(header), body...), nil
}

func randomPassword() (string, error) {
	buf := make([]byte, passwordBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate admin password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// writeFileAtomic writes data to path in one rename so that a reader never sees
// a half-written file, and fsyncs both the file and its directory so a crash
// does not lose the result. The file is created with perm.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}

	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

// RequiresAuth reports whether the web UI listens beyond loopback and therefore
// must be password protected. It errs on the safe side: a DNS name, a malformed
// address or an all-interfaces bind all count as exposed, because none of them
// can be proven loopback.
func (c *Config) RequiresAuth() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return true
	}
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	return !ip.IsLoopback()
}

// Validate reports why calmirror must not start with this configuration. It is
// separate from Load so that a missing admin password can be inspected without
// failing the load, while the daemon still refuses to expose the UI.
//
// No error ever contains a secret: only paths, addresses and field names.
func (c *Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q must be host:port, for example %q", c.Listen, defaultListen)
	}
	if c.DataDir == "" {
		return errors.New("data_dir is empty: set it to the directory that holds accounts.json, state.json and status.json")
	}
	if _, ok := timezone.Parse(c.Timezone); !ok {
		return fmt.Errorf("timezone %q is not a known IANA time zone, for example %q", c.Timezone, defaultTimezone)
	}
	if c.DefaultInterval <= 0 {
		return fmt.Errorf("default_interval must be positive, got %s", c.DefaultInterval)
	}
	if c.LogLines <= 0 {
		return fmt.Errorf("log_lines must be positive, got %d", c.LogLines)
	}
	if c.Notify.HeartbeatGrace <= 0 {
		return fmt.Errorf("notify.heartbeat_grace must be positive, got %s", c.Notify.HeartbeatGrace)
	}
	if c.Notify.AfterFailures < 0 {
		return fmt.Errorf("notify.after_failures must not be negative, got %d", c.Notify.AfterFailures)
	}

	if !c.RequiresAuth() {
		return nil
	}
	if c.Auth.User == "" {
		return fmt.Errorf("listen %q is reachable from other hosts, but auth.user is empty: set auth.user, for example %q", c.Listen, defaultAuthUser)
	}
	passwordPath := cmp.Or(c.Auth.PasswordFile, filepath.Join(c.DataDir, passwordFileName))
	info, err := os.Stat(passwordPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("listen %q is reachable from other hosts, but the password file %s does not exist: run `calmirror --init` to create it, or set auth.password_file", c.Listen, passwordPath)
	case err != nil:
		return fmt.Errorf("listen %q is reachable from other hosts, but the password file %s cannot be read: %w", c.Listen, passwordPath, err)
	case info.Size() == 0:
		return fmt.Errorf("listen %q is reachable from other hosts, but the password file %s is empty: run `calmirror --init` or write an admin password into it", c.Listen, passwordPath)
	}
	return nil
}
