package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeConfig writes body as a config file in a fresh directory and returns its
// path. The file is deliberately not created by InitIfMissing, so Load is
// exercised on its own.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func requireMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}

// TestLoadAppliesDefaults pins the defaults from the design: a config that only
// names data_dir must end up with the documented listener, log buffer, sync
// interval, time zone and notification thresholds.
func TestLoadAppliesDefaults(t *testing.T) {
	// The environment must not decide this test's listener.
	t.Setenv(listenEnvVar, "")
	const dataDir = "/var/lib/calmirror"
	cfg, err := Load(writeConfig(t, "data_dir: "+dataDir+"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Listen != "127.0.0.1:8088" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, "127.0.0.1:8088")
	}
	if cfg.DataDir != dataDir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, dataDir)
	}
	if cfg.LogLines != 500 {
		t.Errorf("LogLines = %d, want 500", cfg.LogLines)
	}
	if cfg.DefaultInterval != 10*time.Minute {
		t.Errorf("DefaultInterval = %s, want 10m", cfg.DefaultInterval)
	}
	if cfg.Timezone != "Europe/Moscow" {
		t.Errorf("Timezone = %q, want %q", cfg.Timezone, "Europe/Moscow")
	}
	// Load does not invent an admin user; a generated config writes one, and an
	// operator who writes auth explicitly keeps it.
	if cfg.Auth.User != "" {
		t.Errorf("Auth.User = %q, want empty", cfg.Auth.User)
	}
	if want := filepath.Join(dataDir, "ui.pass"); cfg.Auth.PasswordFile != want {
		t.Errorf("Auth.PasswordFile = %q, want %q", cfg.Auth.PasswordFile, want)
	}
	if cfg.Notify.WebhookURL != "" || cfg.Notify.HeartbeatURL != "" {
		t.Errorf("Notify URLs = %q, %q, want empty", cfg.Notify.WebhookURL, cfg.Notify.HeartbeatURL)
	}
	if cfg.Notify.AfterFailures != 3 {
		t.Errorf("Notify.AfterFailures = %d, want 3", cfg.Notify.AfterFailures)
	}
	if cfg.Notify.HeartbeatGrace != 45*time.Minute {
		t.Errorf("Notify.HeartbeatGrace = %s, want 45m", cfg.Notify.HeartbeatGrace)
	}
}

// TestLoadKeepsExplicitValues is the other half of the defaults: values that are
// present must survive, including durations that are not whole minutes.
func TestLoadKeepsExplicitValues(t *testing.T) {
	t.Setenv(listenEnvVar, "")
	const body = `
listen: "0.0.0.0:9099"
data_dir: "/srv/calmirror"
log_lines: 42
default_interval: "1m30s"
timezone: "UTC"
auth:
  user: "mirror"
  password_file: "/run/secrets/ui.pass"
notify:
  webhook_url: "https://ntfy.sh/calmirror"
  heartbeat_url: "https://hc-ping.com/example"
  after_failures: 7
  heartbeat_grace: "2h"
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Listen != "0.0.0.0:9099" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if cfg.DataDir != "/srv/calmirror" {
		t.Errorf("DataDir = %q", cfg.DataDir)
	}
	if cfg.LogLines != 42 {
		t.Errorf("LogLines = %d", cfg.LogLines)
	}
	if cfg.DefaultInterval != 90*time.Second {
		t.Errorf("DefaultInterval = %s, want 1m30s", cfg.DefaultInterval)
	}
	if cfg.Timezone != "UTC" {
		t.Errorf("Timezone = %q", cfg.Timezone)
	}
	if cfg.Auth.User != "mirror" || cfg.Auth.PasswordFile != "/run/secrets/ui.pass" {
		t.Errorf("Auth = %+v", cfg.Auth)
	}
	if cfg.Notify.WebhookURL != "https://ntfy.sh/calmirror" || cfg.Notify.HeartbeatURL != "https://hc-ping.com/example" {
		t.Errorf("Notify URLs = %q, %q", cfg.Notify.WebhookURL, cfg.Notify.HeartbeatURL)
	}
	if cfg.Notify.AfterFailures != 7 {
		t.Errorf("Notify.AfterFailures = %d", cfg.Notify.AfterFailures)
	}
	if cfg.Notify.HeartbeatGrace != 2*time.Hour {
		t.Errorf("Notify.HeartbeatGrace = %s", cfg.Notify.HeartbeatGrace)
	}
}

// TestLoadListenFromEnv pins the one setting that comes from the environment:
// CALMIRROR_LISTEN replaces the file's listener, so the container can publish a
// port without the operator editing the config a first start just wrote. An
// empty variable is the same as an unset one: the file keeps its value.
func TestLoadListenFromEnv(t *testing.T) {
	const body = "listen: \"127.0.0.1:8088\"\ndata_dir: \"/var/lib/calmirror\"\n"

	cases := []struct {
		name string
		env  string
		want string
	}{
		{name: "set wins over the file", env: "0.0.0.0:8088", want: "0.0.0.0:8088"},
		// An empty value must not blank the listener out: the file keeps its own.
		{name: "empty keeps the file", env: "", want: "127.0.0.1:8088"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(listenEnvVar, tc.env)
			cfg, err := Load(writeConfig(t, body))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Listen != tc.want {
				t.Errorf("Listen = %q, want %q", cfg.Listen, tc.want)
			}
		})
	}
}

// TestLoadRejectsUnknownKeys guards against the silent-default trap: a typo must
// stop startup, not quietly take the default. The key name has to be in the
// error so the operator can find it.
func TestLoadRejectsUnknownKeys(t *testing.T) {
	cases := []struct {
		name string
		body string
		key  string
	}{
		{
			name: "top level",
			body: "listne: \"0.0.0.0:8088\"\n",
			key:  "listne",
		},
		{
			name: "auth section",
			body: "auth:\n  user: admin\n  passwd_file: /etc/calmirror/ui.pass\n",
			key:  "passwd_file",
		},
		{
			name: "notify section",
			body: "notify:\n  webhook: https://ntfy.sh/example\n",
			key:  "webhook",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatalf("Load accepted an unknown key %q", tc.key)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error %q does not name the unknown key %q", err, tc.key)
			}
		})
	}
}

// TestLoadRejectsBadDurations keeps a malformed interval from being silently
// treated as the default: "10 minutes" is not 10m.
func TestLoadRejectsBadDurations(t *testing.T) {
	cases := []struct {
		name string
		body string
		key  string
	}{
		{name: "default_interval", body: "default_interval: \"10 minutes\"\n", key: "default_interval"},
		{name: "heartbeat_grace", body: "notify:\n  heartbeat_grace: \"soon\"\n", key: "heartbeat_grace"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatalf("Load accepted %s with an invalid duration", tc.key)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error %q does not name %q", err, tc.key)
			}
		})
	}
}

func TestLoadFailsOnMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.yaml")
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load accepted a missing file")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %q does not wrap fs.ErrNotExist", err)
	}
}

// TestInitIfMissingCreatesPasswordOnce covers the first-run contract: the data
// directory and both files appear with tight permissions, the printed password
// is the one in ui.pass, and a second run neither reports creation nor replaces
// anything.
func TestInitIfMissingCreatesPasswordOnce(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "var", "lib", "calmirror")
	configPath := filepath.Join(root, "config.yaml")

	password, created, err := InitIfMissing(dataDir, configPath)
	if err != nil {
		t.Fatalf("InitIfMissing: %v", err)
	}
	if !created {
		t.Fatal("first InitIfMissing reported created=false")
	}
	if len(password) < 24 {
		t.Fatalf("password has %d characters, want at least 24", len(password))
	}

	passwordPath := filepath.Join(dataDir, "ui.pass")
	stored, err := os.ReadFile(passwordPath)
	if err != nil {
		t.Fatalf("read ui.pass: %v", err)
	}
	if string(stored) != password {
		t.Errorf("ui.pass holds %q, want the returned password %q", stored, password)
	}

	requireMode(t, dataDir, 0o700)
	requireMode(t, passwordPath, 0o600)
	requireMode(t, configPath, 0o600)

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("generated config does not load: %v", err)
	}
	if cfg.DataDir != dataDir {
		t.Errorf("generated config DataDir = %q, want %q", cfg.DataDir, dataDir)
	}
	if cfg.Auth.PasswordFile != passwordPath {
		t.Errorf("generated config password_file = %q, want %q", cfg.Auth.PasswordFile, passwordPath)
	}
	if cfg.Auth.User == "" {
		t.Error("generated config has no auth.user")
	}
	if cfg.DefaultInterval != 10*time.Minute {
		t.Errorf("generated config default_interval = %s, want 10m", cfg.DefaultInterval)
	}
	if cfg.Notify.HeartbeatGrace != 45*time.Minute {
		t.Errorf("generated config heartbeat_grace = %s, want 45m", cfg.Notify.HeartbeatGrace)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("generated config is not valid: %v", err)
	}

	beforeConfig, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	beforePassword, err := os.Stat(passwordPath)
	if err != nil {
		t.Fatalf("stat ui.pass: %v", err)
	}

	second, createdAgain, err := InitIfMissing(dataDir, configPath)
	if err != nil {
		t.Fatalf("second InitIfMissing: %v", err)
	}
	if createdAgain {
		t.Error("second InitIfMissing reported created=true")
	}
	if second != "" {
		t.Errorf("second InitIfMissing returned a password %q, want none", second)
	}
	afterConfig, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("stat config after second run: %v", err)
	}
	afterPassword, err := os.Stat(passwordPath)
	if err != nil {
		t.Fatalf("stat ui.pass after second run: %v", err)
	}
	if !os.SameFile(beforeConfig, afterConfig) {
		t.Error("second InitIfMissing replaced config.yaml")
	}
	if !os.SameFile(beforePassword, afterPassword) {
		t.Error("second InitIfMissing replaced ui.pass")
	}
}

// TestRequiresAuthForExposedListeners pins the loopback decision. Anything that
// cannot be proven loopback — including a DNS name or an all-interfaces bind —
// counts as exposed.
func TestRequiresAuthForExposedListeners(t *testing.T) {
	cases := []struct {
		listen string
		want   bool
	}{
		{listen: "127.0.0.1:8088", want: false},
		{listen: "localhost:8088", want: false},
		{listen: "[::1]:8088", want: false},
		{listen: "0.0.0.0:8088", want: true},
		{listen: ":8088", want: true},
		{listen: "192.168.1.10:8088", want: true},
		{listen: "calmirror.example.com:8088", want: true},
		{listen: "8088", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.listen, func(t *testing.T) {
			cfg := &Config{Listen: tc.listen}
			if got := cfg.RequiresAuth(); got != tc.want {
				t.Errorf("RequiresAuth() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestValidateDemandsPasswordWhenExposed is the startup gate: an exposed
// listener may load without a password, but Validate must refuse to run and say
// what to do.
func TestValidateDemandsPasswordWhenExposed(t *testing.T) {
	dataDir := t.TempDir()
	// password_file is omitted on purpose: it defaults to <data_dir>/ui.pass.
	path := writeConfig(t, "listen: \"0.0.0.0:8088\"\ndata_dir: "+dataDir+"\nauth:\n  user: admin\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load must not fail on a missing password: %v", err)
	}
	if !cfg.RequiresAuth() {
		t.Fatal("RequiresAuth() = false for an exposed listener")
	}

	err = cfg.Validate()
	if err == nil {
		t.Fatal("Validate accepted an exposed listener without a password")
	}
	if msg := err.Error(); !strings.Contains(msg, "ui.pass") || !strings.Contains(msg, "--init") {
		t.Errorf("error %q does not tell the operator about ui.pass and --init", msg)
	}

	passwordPath := filepath.Join(dataDir, "ui.pass")
	if err := os.WriteFile(passwordPath, nil, 0o600); err != nil {
		t.Fatalf("write empty ui.pass: %v", err)
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("Validate accepted an empty password file: %v", err)
	}

	if err := os.WriteFile(passwordPath, []byte("a-long-enough-test-password"), 0o600); err != nil {
		t.Fatalf("write ui.pass: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate rejected a configured password: %v", err)
	}
}

// TestValidateAcceptsLoopbackWithoutPassword keeps the default install usable
// without auth: only exposed listeners need one.
func TestValidateAcceptsLoopbackWithoutPassword(t *testing.T) {
	path := writeConfig(t, "listen: \"127.0.0.1:8088\"\ndata_dir: "+t.TempDir()+"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RequiresAuth() {
		t.Fatal("RequiresAuth() = true for a loopback listener")
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate rejected a loopback config without auth: %v", err)
	}
}

// TestValidateRejectsUnusableFields catches configuration mistakes before the
// scheduler or the HTTP server starts.
func TestValidateRejectsUnusableFields(t *testing.T) {
	dataDir := t.TempDir()
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "listen without port", body: "listen: \"8088\"\ndata_dir: " + dataDir + "\n", want: "host:port"},
		{name: "data_dir missing", body: "listen: \"127.0.0.1:8088\"\n", want: "data_dir"},
		{name: "unknown timezone", body: "listen: \"127.0.0.1:8088\"\ndata_dir: " + dataDir + "\ntimezone: \"Mars/Olympus\"\n", want: "timezone"},
		{name: "negative log lines", body: "listen: \"127.0.0.1:8088\"\ndata_dir: " + dataDir + "\nlog_lines: -5\n", want: "log_lines"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.body))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			err = cfg.Validate()
			if err == nil {
				t.Fatalf("Validate accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}
