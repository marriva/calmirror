// Command calmirror keeps one CalDAV calendar mirrored into another.
//
// It is one binary and one process: a scheduler that runs the configured rules
// on their intervals, and a small admin UI that manages the rules. Starting the
// container is the whole installation — on a first start the process creates the
// data directory, a config file and a random admin password, prints the
// credentials once to stdout and carries on with what it just wrote.
//
// The process is meant to be supervised (docker compose, systemd). It therefore
// exits on its own when the mirror stops making progress: a restart is the only
// recovery a small box has left, and the deadman switch in front of it cannot
// restart anything.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	// The zone database is embedded so that a scratch container resolves
	// "Europe/Moscow" without a tzdata package in the image.
	_ "time/tzdata"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/config"
	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/logbuf"
	"github.com/marriva/calmirror/internal/calmirror/notify"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/calmirror/web"
	"github.com/marriva/calmirror/internal/timezone"
)

const (
	// defaultConfigPath and defaultDataDir are the paths the container image
	// uses. They are what makes a first start work with no flags at all: the
	// data directory must be known before any config file exists.
	defaultConfigPath = "/etc/calmirror/config.yaml"
	defaultDataDir    = "/var/lib/calmirror"

	// passwordFileName is the name config.InitIfMissing gives the generated
	// password inside the data directory.
	passwordFileName = "ui.pass"

	// defaultAuthUser is the login a generated config carries; it is also what
	// the one-time credentials line shows when a hand-written config sets none.
	defaultAuthUser = "admin"

	// firstRunDelay is how long the scheduler waits before its first run. A
	// fresh machine has usually just set its clock from the network, and a TLS
	// handshake against a wrong clock fails.
	firstRunDelay = 30 * time.Second

	// jitterFraction is the share of a wake-up interval that is spread
	// randomly, so two instances (and their retries) do not hit a server in
	// lockstep.
	jitterFraction = 0.1

	// overdueIntervals is how many rule intervals may pass without a successful
	// run before the process exits for its supervisor to restart it (§9.8).
	overdueIntervals = 3

	// fallbackInterval stands in for a configuration and a rule that both leave
	// the interval empty. config.Load applies a default, so this is only for a
	// hand-built Config.
	fallbackInterval = 10 * time.Minute

	// sideEffectTimeout bounds the notification and heartbeat that follow a run:
	// they must finish even when the run's own context is being torn down, and
	// they must never hold the scheduler longer than this.
	sideEffectTimeout = 15 * time.Second

	// shutdownTimeout bounds the HTTP drain at exit.
	shutdownTimeout = 10 * time.Second

	// readHeaderTimeout, readTimeout and idleTimeout are the server's
	// slow-client protection. There is deliberately no write timeout: the
	// manual-run route answers only after a whole run, which may take half the
	// rule's interval.
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 2 * time.Minute
)

// version is the build's version, set at release time with
// -ldflags "-X main.version=…".
var version = "dev"

// The parsed command line. The flag set writes into these; run reads them.
var (
	configPath = defaultConfigPath
	initOnly   bool
	once       bool
	dryRun     bool

	// Offline rule management: --purge-rule removes one rule from accounts.json
	// without touching any calendar.
	purgeRule string

	// The offline file commands. --backup writes one archive of the installation,
	// --restore puts it back; both take the data directory lock and touch no
	// calendar.
	backupPath  string
	restorePath string
)

// errRulesFailed is --once's non-zero exit: the command did what it was asked —
// the pass ran to the end and the summary is printed — but at least one rule did
// not finish, and a cron job or a script has to be able to see that.
var errRulesFailed = errors.New("calmirror: --once: at least one rule failed")

// output is the stream for what the operator has to read: the one-time
// credentials and the --once summary. It is os.Stdout for the process and a
// buffer in a test. The log has its own writer, which also feeds the admin UI's
// /logs page — that is exactly why the password never goes through it.
var output io.Writer = os.Stdout

// main parses the flags and starts the command. Everything else lives in
// realMain so that a test can drive the whole command — including its exit code
// and its output — without killing the test binary.
func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// realMain is the command. It returns the process exit code: 0 for a clean run,
// 1 for a failure (a self-exit is one: the supervisor is supposed to restart
// the process), 2 for a bad command line.
func realMain(args []string, out, errOut io.Writer) int {
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	output = out

	if err := parseFlags(args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// A signal only cancels the context: the HTTP server, the scheduler and the
	// run in flight each decide where they can stop safely.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The offline file commands run against a stopped mirror and never start the
	// daemon. They load the configuration as it is, without prepare's first-start
	// initialisation: a backup must not create what it was meant to copy, and a
	// restore must work while the config it replaces is broken or missing.
	if backupPath != "" || restorePath != "" {
		cfg, err := config.Load(configPath)
		if err != nil {
			fmt.Fprintf(errOut, "calmirror: %v\n", err)
			return 1
		}
		if backupPath != "" {
			err = runBackup(cfg, configPath, backupPath)
		} else {
			err = runRestore(cfg, configPath, restorePath)
		}
		if err != nil {
			fmt.Fprintf(errOut, "calmirror: %v\n", err)
			return 1
		}
		return 0
	}

	// Offline rule management runs against a stopped mirror and never starts the
	// daemon or triggers first-start initialisation.
	if purgeRule != "" {
		cfg, err := loadOfflineConfig()
		if err != nil {
			fmt.Fprintf(errOut, "calmirror: %v\n", err)
			return 1
		}
		if err := runPurgeRule(cfg, purgeRule); err != nil {
			fmt.Fprintf(errOut, "calmirror: %v\n", err)
			return 1
		}
		return 0
	}

	cfg, done, err := prepare()
	if err != nil {
		fmt.Fprintf(errOut, "calmirror: %v\n", err)
		return 1
	}
	if done {
		return 0
	}

	if once {
		err = runOnce(ctx, cfg, dryRun)
	} else {
		err = run(ctx, cfg)
	}
	if errors.Is(err, errRulesFailed) {
		// The summary already said how many rules failed; a second line would
		// only repeat it. The exit code is the machine-readable half.
		return 1
	}
	if err != nil {
		fmt.Fprintf(errOut, "calmirror: %v\n", err)
		return 1
	}
	return 0
}

// parseFlags reads the command line. -h prints the usage; an unknown flag or a
// stray argument is an error. The flags are the whole interface, and a typo in
// one must never be taken as "start the daemon".
func parseFlags(args []string, errOut io.Writer) error {
	flags := flag.NewFlagSet("calmirror", flag.ContinueOnError)
	flags.SetOutput(errOut)
	flags.StringVar(&configPath, "config", defaultConfigPath, "path to the YAML configuration file")
	flags.BoolVar(&initOnly, "init", false, "create the data directory, a config file and an admin password, then exit")
	flags.BoolVar(&once, "once", false, "run every enabled rule once, print a summary, and exit")
	flags.BoolVar(&dryRun, "dry-run", false, "with --once, report what would happen and write nothing")
	flags.StringVar(&purgeRule, "purge-rule", "", "remove one rule from accounts.json and exit")
	flags.StringVar(&backupPath, "backup", "", "write one archive of config.yaml, ui.pass, accounts.json, state.json and status.json, then exit")
	flags.StringVar(&restorePath, "restore", "", "restore the files of an archive written by --backup, then exit")
	if err := flags.Parse(args); err != nil {
		// The flag package has already printed its own message.
		return err
	}
	if flags.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q: calmirror takes flags only", flags.Arg(0))
		fmt.Fprintf(errOut, "calmirror: %v\n", err)
		return err
	}
	set := make(map[string]bool, flags.NFlag())
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if err := validateModes(set); err != nil {
		// Unlike a flag-package error, this one has not been printed yet.
		fmt.Fprintf(errOut, "calmirror: %v\n", err)
		return err
	}
	return nil
}

// validateModes refuses flag combinations that cannot mean what the operator
// wants. These are argument errors (exit code 2), decided before the
// configuration is read: a mistyped command must not reach a data directory.
func validateModes(set map[string]bool) error {
	switch {
	case set["purge-rule"] && strings.TrimSpace(purgeRule) == "":
		return errors.New("--purge-rule requires a rule ID: --purge-rule <id>")
	case purgeRule != "" && (once || initOnly):
		return errors.New("--purge-rule cannot be combined with --once or --init")
	case purgeRule != "" && dryRun:
		return errors.New("--dry-run has no effect on --purge-rule: it only edits accounts.json and never touches calendars")
	case set["backup"] && strings.TrimSpace(backupPath) == "":
		return errors.New("--backup requires an archive path: --backup <file.tar.gz>")
	case set["restore"] && strings.TrimSpace(restorePath) == "":
		return errors.New("--restore requires an archive path: --restore <file.tar.gz>")
	case backupPath != "" && restorePath != "":
		return errors.New("--backup and --restore are separate commands: choose one")
	case (backupPath != "" || restorePath != "") && (once || initOnly):
		return errors.New("--backup and --restore cannot be combined with --once or --init")
	case (backupPath != "" || restorePath != "") && purgeRule != "":
		return errors.New("--backup and --restore cannot be combined with --purge-rule: choose one command")
	case (backupPath != "" || restorePath != "") && dryRun:
		return errors.New("--dry-run has no effect on --backup or --restore: these commands write files")
	}
	return nil
}

// prepare gets calmirror from "a container with a volume" to "a loaded, valid
// configuration", which is the only part of the startup that changes files:
//
//   - a missing config file, or a data directory that is missing or empty, is a
//     first start: the directory, a config file (when absent) and a random
//     password are created, and the credentials are printed exactly once;
//   - --init asks for the same creation explicitly and then stops;
//   - otherwise nothing is written and nothing is printed.
//
// done reports that the command has nothing left to do (--init).
func prepare() (*config.Config, bool, error) {
	cfg, err := config.Load(configPath)
	missingConfig := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missingConfig {
		return nil, false, err
	}

	// A config file that exists but points at an empty (or still absent) data
	// directory is the same first start as a container with no config at all:
	// the volume is fresh.
	needInit := missingConfig
	if !missingConfig {
		empty, err := dataDirEmpty(cfg.DataDir)
		if err != nil {
			return nil, false, err
		}
		needInit = empty
	}

	if !initOnly && !needInit {
		if err := validateForRun(cfg); err != nil {
			return nil, false, err
		}
		return cfg, false, nil
	}

	dataDir := defaultDataDir
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	password, _, err := config.InitIfMissing(dataDir, configPath)
	if err != nil {
		return nil, false, err
	}
	// Load again: what was just created is now the configuration. Load also
	// resolves the default password path against the data directory.
	cfg, err = config.Load(configPath)
	if err != nil {
		return nil, false, err
	}
	passwordPath := filepath.Join(dataDir, passwordFileName)
	switch {
	case password != "":
		printCredentials(cfg, passwordPath, password)
	case initOnly:
		fmt.Fprintf(output, "calmirror: --init: %s already holds everything it needs; nothing was created\n", dataDir)
	}
	if initOnly {
		return cfg, true, nil
	}
	if err := validateForRun(cfg); err != nil {
		return nil, false, err
	}
	return cfg, false, nil
}

// validateForRun is the last check before any work starts, plus the one flag
// combination that makes no sense.
func validateForRun(cfg *config.Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if dryRun && !once {
		return errors.New("--dry-run needs --once: a daemon cannot preview forever")
	}
	return nil
}

// dataDirEmpty reports whether dir holds nothing yet. A missing directory is
// empty by definition; an unreadable one is an error, because it must not be
// mistaken for a first start that would then write beside it.
func dataDirEmpty(dir string) (bool, error) {
	if dir == "" {
		// config.Validate reports the empty data_dir with a better message.
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect data_dir %s: %w", dir, err)
	}
	return len(entries) == 0, nil
}

// printCredentials writes the first-start credentials. Exactly one line carries
// the password: this is the operator's only copy, and a log line is a copy in
// somebody's bug report. output is stdout, not the logging writer, so the
// secret never enters the ring buffer behind /logs either.
func printCredentials(cfg *config.Config, passwordPath, password string) {
	login := cfg.Auth.User
	if login == "" {
		login = defaultAuthUser
	}
	fmt.Fprintf(output, "calmirror: first start: UI login %q, password %q\n", login, password)
	fmt.Fprintf(output, "calmirror: the password is stored in %s and is shown only once\n", passwordPath)
	if cfg.Auth.User == "" {
		fmt.Fprintf(output, "calmirror: set auth.user: %s in %s to sign in with it\n", login, configPath)
	}
}

// run is the daemon for a loaded configuration: it opens the data directory,
// serves the admin UI and schedules the rules until ctx is cancelled or the
// mirror must exit for a supervisor to restart it.
func run(ctx context.Context, cfg *config.Config) error {
	return newDaemon(cfg, output).serve(ctx)
}

// runOnce is --once: one pass over the enabled rules, a summary, and no daemon.
// It takes the directory lock like the daemon does, so it is the command for a
// stopped mirror (§9.2), and it deliberately neither pings the deadman nor sends
// notifications: both describe the daemon, and this is what an operator runs
// next to it.
func runOnce(ctx context.Context, cfg *config.Config, dry bool) error {
	return newDaemon(cfg, output).runOnce(ctx, dry)
}

// loadOfflineConfig loads the configuration an offline command works from.
// Unlike prepare it never initialises anything: it reads an existing
// installation.
func loadOfflineConfig() (*config.Config, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// lockedStoreError says what to do about a data directory the daemon holds, and
// names the command the operator was running.
func lockedStoreError(dataDir, action string, err error) error {
	if errors.Is(err, store.ErrLocked) {
		return fmt.Errorf("stop calmirror %s: data directory %s is locked by a running process", action, dataDir)
	}
	return err
}

// runPurgeRule is --purge-rule: remove one rule from accounts.json and change
// nothing else. The copies the rule made stay where they are — the web UI's
// delete flow is the online equivalent, and this is the offline one.
func runPurgeRule(cfg *config.Config, ruleID string) error {
	s, err := store.Open(cfg.DataDir)
	if err != nil {
		return lockedStoreError(cfg.DataDir, "before removing a rule", err)
	}
	defer func() { _ = s.Close() }()

	accounts := s.Accounts()
	index := -1
	for i := range accounts.Rules {
		if accounts.Rules[i].ID == ruleID {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("rule %q not found in accounts.json: check the rule ID", ruleID)
	}
	accounts.Rules = slices.Delete(accounts.Rules, index, index+1)
	// SaveAccounts keeps the optimistic revision the store handed out: a hand
	// edit made while the command ran is refused instead of overwritten.
	if err := s.SaveAccounts(accounts); err != nil {
		return fmt.Errorf("save accounts.json: %w", err)
	}
	fmt.Fprintf(output, "calmirror: --purge-rule: removed rule %q from accounts.json\n", ruleID)
	return nil
}

// daemon is one run of the process with its dependencies built.
type daemon struct {
	cfg  *config.Config
	out  io.Writer
	log  *slog.Logger
	logs *logbuf.Buffer
	now  func() time.Time

	store    *store.Store
	runner   *engine.Runner
	notifier *notify.Notifier
	loc      *time.Location
}

// newDaemon builds the parts that exist before any file is opened: the log that
// goes to stdout and to the ring buffer the admin UI serves at /logs, the clock,
// and the output stream.
func newDaemon(cfg *config.Config, out io.Writer) *daemon {
	if out == nil {
		out = os.Stdout
	}
	logs := logbuf.New(cfg.LogLines)
	log := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stdout, logs), &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	// Packages that were handed a logger only optionally (caldavkit, a future
	// caller) fall back to the process log, and it must be this one.
	slog.SetDefault(log)
	return &daemon{cfg: cfg, out: out, log: log, logs: logs, now: time.Now}
}

// open takes the data directory's lock and builds the engine and the notifier.
// The caller closes the daemon.
func (d *daemon) open() error {
	accounts, err := store.Open(d.cfg.DataDir)
	if err != nil {
		return err
	}
	d.store = accounts

	d.loc = time.Local
	if loc, ok := timezone.Parse(d.cfg.Timezone); ok {
		d.loc = loc
	} else {
		// config.Validate refuses an unknown zone, so this is a hand-built
		// Config: usable timestamps are better than a panic.
		d.log.Warn("calmirror: unknown time zone, timestamps use the machine's zone", "timezone", d.cfg.Timezone)
	}

	d.notifier = notify.New(d.cfg.Notify.WebhookURL, d.cfg.Notify.HeartbeatURL)
	d.notifier.AfterFailures = d.cfg.Notify.AfterFailures
	d.notifier.Log = d.log

	d.runner = engine.New(engine.Deps{
		Store:     d.store,
		ClientFor: d.collectionClient,
		Now:       d.now,
		Log:       d.log,
		DataDir:   d.cfg.DataDir,
		Location:  d.loc,
	})
	return nil
}

// close releases the data directory's lock.
func (d *daemon) close() {
	if d.store == nil {
		return
	}
	if err := d.store.Close(); err != nil {
		d.log.Warn("calmirror: closing the data directory failed", "error", err)
	}
}

// newClient builds the CalDAV client of one connection. It is the factory the
// daemon and the admin UI share: a rule and the "Test" button reach the
// server with the same endpoint, credentials and client settings.
func newClient(connection store.Connection) (*caldavkit.Client, error) {
	return caldavkit.New(caldavkit.Config{
		Endpoint: connection.URL,
		Username: connection.Username,
		Password: connection.Password,
	})
}

// collectionClient adapts newClient to the engine's interface. The nil check
// keeps a typed nil *caldavkit.Client from becoming a non-nil interface value
// the engine would happily call a method on.
func (d *daemon) collectionClient(connection store.Connection) (engine.CollectionClient, error) {
	client, err := newClient(connection)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// serve is the daemon proper. It returns nil after a graceful shutdown, and an
// error when the mirror must exit: the scheduler failing, the listener failing,
// or a selfExitError because nothing has succeeded for too long.
func (d *daemon) serve(ctx context.Context) error {
	if err := d.open(); err != nil {
		return err
	}
	defer d.close()

	// status.json is disposable and the engine rewrites it on every run. Read it
	// once here only to say what the process is about to do; a broken file is the
	// first run's problem, not a reason not to start.
	st, err := status.Load(d.cfg.DataDir)
	if err != nil {
		d.log.Warn("calmirror: status is unreadable, the first run starts from a fresh one", "error", err)
	}
	accounts := d.store.Accounts()
	d.log.Info("calmirror: starting", "version", version, "listen", d.cfg.Listen,
		"data_dir", d.cfg.DataDir, "rules", len(accounts.Rules),
		"enabled", len(enabledRules(accounts)), "last_run", st.RunID)

	admin := web.New(web.Deps{
		Config:    d.cfg,
		Store:     d.store,
		Log:       d.log,
		Logs:      d.logs,
		ClientFor: newClient,
		Runner:    d.runner,
		// The daemon exits for real: the restart button is supposed to end the
		// process so the supervisor starts it again.
		Exit:      os.Exit,
		Version:   version,
		Now:       d.now,
		StartedAt: d.now(),
	})

	listener, err := net.Listen("tcp", d.cfg.Listen)
	if err != nil {
		return fmt.Errorf("calmirror: listen on %s: %w", d.cfg.Listen, err)
	}
	httpServer := &http.Server{
		Handler:           admin.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(d.log.Handler(), slog.LevelWarn),
	}
	d.log.Info("calmirror: admin UI is listening", "address", listener.Addr().String())

	serveErr := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	// The scheduler gets a cancel of its own so that a failed listener can stop
	// it too, instead of leaving it running while the process tears down.
	runCtx, stopScheduler := context.WithCancel(ctx)
	defer stopScheduler()
	schedulerErr := make(chan error, 1)
	go func() { schedulerErr <- d.schedule(runCtx) }()

	var runErr error
	schedulerStopped := false
	select {
	case <-ctx.Done():
		d.log.Info("calmirror: shutting down")
	case runErr = <-schedulerErr:
		schedulerStopped = true
		if runErr != nil {
			d.log.Error("calmirror: the scheduler stopped", "error", runErr)
		}
	case err := <-serveErr:
		runErr = fmt.Errorf("calmirror: serving the admin UI on %s: %w", d.cfg.Listen, err)
		d.log.Error("calmirror: the admin UI stopped", "error", err)
	}
	stopScheduler()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	err = httpServer.Shutdown(shutdownCtx)
	cancel()
	if err != nil {
		d.log.Warn("calmirror: the admin UI did not shut down cleanly", "error", err)
	}

	if !schedulerStopped {
		// The scheduler returns once the run in flight has stopped at an object
		// boundary (the engine checks its context between objects), so shutdown
		// does not leave a calendar half-written. The run's own deadline bounds
		// the wait.
		if err := <-schedulerErr; err != nil && runErr == nil {
			runErr = err
		}
	}
	if runErr != nil {
		return runErr
	}
	d.log.Info("calmirror: stopped")
	return nil
}

// runOnce makes the single pass --once asks for.
func (d *daemon) runOnce(ctx context.Context, dry bool) error {
	if err := d.open(); err != nil {
		return err
	}
	defer d.close()

	rules := enabledRules(d.store.Accounts())
	if len(rules) == 0 {
		fmt.Fprintln(d.out, "calmirror: --once: no enabled rules, nothing to do")
		return nil
	}
	if dry {
		fmt.Fprintf(d.out, "calmirror: --once: a dry run over %d rules, nothing is written\n", len(rules))
	} else {
		fmt.Fprintf(d.out, "calmirror: --once: running %d rules\n", len(rules))
	}

	failed := 0
	for _, rule := range rules {
		interval := d.intervalOf(rule)
		runCtx, cancel := context.WithTimeout(ctx, runDeadline(interval))
		result, err := d.runner.Run(runCtx, rule.ID, dry)
		cancel()
		if err != nil {
			var interrupted *engine.InterruptedError
			if errors.As(err, &interrupted) {
				// A cancelled --once (Ctrl-C) is the operator ending the pass, not a
				// rule that failed: it is reported and not counted. The whole error
				// is printed because the engine joins any state or status save
				// failure into it, and the cause says which interruption it was.
				// The typed error's text already starts with "calmirror:", so the
				// summary line gets no second prefix.
				fmt.Fprintf(d.out, "%v\n", err)
				if ctx.Err() != nil {
					break
				}
				continue
			}
			// A failed rule is reported and the pass goes on: one broken rule
			// must not hide the state of the others. The failure is still counted
			// for the exit code, because a cron job has to notice it.
			failed++
			fmt.Fprintf(d.out, "calmirror: rule %q: failed: %v\n", rule.ID, err)
			continue
		}
		label := ""
		if dry {
			label = "dry run, would have "
		}
		fmt.Fprintf(d.out, "calmirror: rule %q: %s%s\n", rule.ID, label, countersLine(result))
	}
	fmt.Fprintf(d.out, "calmirror: --once: %d rules, %d failed\n", len(rules), failed)
	if failed > 0 {
		return errRulesFailed
	}
	return nil
}

// schedule is the daemon's one scheduling goroutine. It wakes at the shortest
// enabled interval (jittered) and runs every rule that is due, one at a time:
// the engine serialises its own persistence, and a mirror is not in a hurry.
func (d *daemon) schedule(ctx context.Context) error {
	started := d.now()
	// The first run waits a little: a fresh machine sets its clock from the
	// network at boot, and the first TLS handshake against a wrong clock fails.
	delay := min(firstRunDelay, d.tickInterval())
	for {
		timer := time.NewTimer(withJitter(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}

		if err := d.tick(ctx, started); err != nil {
			return err
		}
		delay = d.nextWake(d.now())
	}
}

// minWake keeps a busy loop out of the scheduler when a rule is due right now.
const minWake = 5 * time.Second

// nextWake is how long the scheduler sleeps before it looks at the rules again:
// the earliest moment one of them becomes due, never longer than the tick
// interval and never shorter than minWake.
//
// A fixed sleep stretched a ten-minute rule into roughly twelve to twenty
// minutes: the sleep began when the run finished, not when the rule was due, so
// the interval carried the run's own duration, the jitter, and the wait of a run
// that started late. Anchoring the sleep to the rule's own clock makes the
// interval mean what the form says.
func (d *daemon) nextWake(now time.Time) time.Duration {
	wake := d.tickInterval()
	st, err := status.Load(d.cfg.DataDir)
	if err != nil {
		// An unreadable status.json says nothing about when a rule last ran, so
		// it cannot justify "due right now": treating every rule as due would
		// wake at the floor — five seconds — and start a full pass each time,
		// because the pass that could rewrite status.json is the one being
		// waited for. One full tick is the honest answer; the run that tick
		// starts writes a readable status.json again.
		return wake
	}
	for _, rule := range enabledRules(d.store.Accounts()) {
		interval := d.intervalOf(rule)
		var anchor time.Time
		if err == nil {
			if ruleStatus := st.Rules[rule.ID]; ruleStatus != nil {
				anchor = ruleStatus.LastSuccessAt
				if ruleStatus.LastRunAt.After(anchor) {
					// A failed run moves the clock too: without this a rule that
					// cannot reach its server would be retried every few seconds.
					anchor = ruleStatus.LastRunAt
				}
			}
		}
		wait := time.Duration(0)
		if !anchor.IsZero() {
			wait = anchor.Add(interval).Sub(now)
			if wait < 0 {
				wait = 0
			}
		}
		if wait < wake {
			wake = wait
		}
	}
	// The floor keeps a busy loop out of the scheduler when a rule is due right
	// now. It must never exceed the tick itself: a test with a 50ms rule needs a
	// 50ms floor, not five seconds.
	floor := min(minWake, d.tickInterval())
	if wake < floor {
		wake = floor
	}
	return wake
}

// tick runs every enabled rule that is due and then decides whether the mirror
// has made no progress for so long that a restart is the only way out.
func (d *daemon) tick(ctx context.Context, started time.Time) error {
	accounts := d.store.Accounts()
	rules := enabledRules(accounts)
	if len(rules) == 0 {
		// An empty mirror is not an outage: the process lives and the deadman is
		// never pinged (§9.8).
		return nil
	}

	st, err := status.Load(d.cfg.DataDir)
	if err != nil {
		// status.json is disposable: a file this build cannot read is reported,
		// and the run's own report replaces it.
		d.log.Warn("calmirror: status is unreadable, treating every rule as due", "error", err)
		st = status.Status{}
	}

	now := d.now()
	for _, rule := range rules {
		if ctx.Err() != nil {
			// A shutdown between two rules: the next run would be cancelled the
			// moment it starts, so the tick ends here instead.
			return nil
		}
		interval := d.intervalOf(rule)
		if !due(st.Rules[rule.ID], interval, now) {
			continue
		}
		d.runRule(ctx, rule, interval)
		// The engine rewrote status.json; read it back so the next rule's due
		// check and the stall check see the run that just happened.
		if reloaded, err := status.Load(d.cfg.DataDir); err == nil {
			st = reloaded
		}
	}
	return d.stalled(st, rules, started)
}

// runRule makes one run and reports what it did, in the spec's order: run,
// notify, heartbeat. Neither of the last two can fail the run. A failed run is
// notified too — the transition ok → fail is exactly the news — while a run an
// interruption stopped is silent, because it is neither a success nor a failure.
func (d *daemon) runRule(ctx context.Context, rule store.Rule, interval time.Duration) {
	// A scheduled run is not tied to any HTTP request, and a shutdown must not
	// tear it in half: it works on a context of its own. context.WithoutCancel
	// keeps the daemon's values and drops its cancellation, and the half-interval
	// deadline §9.4 asks for bounds the work. The watcher below is the one thing
	// that ends the run early — a shutdown — and it lets the engine stop at the
	// next object boundary rather than being killed mid-write.
	runCtx, cancelRun := context.WithTimeout(context.WithoutCancel(ctx), runDeadline(interval))
	defer cancelRun()
	stopOnShutdown := context.AfterFunc(ctx, cancelRun)
	defer stopOnShutdown()

	result, err := d.runner.Run(runCtx, rule.ID, false)
	if err != nil {
		var interrupted *engine.InterruptedError
		if errors.As(err, &interrupted) {
			// A shutdown (or the run's own deadline) stopped the run at an object
			// boundary. The engine already kept the records it completed and left
			// the fail streak, the last success and the counters alone, so this is
			// a shutdown, not a rule failure — one line and no notification.
			//
			// The error is logged whole: the engine joins a state or status save
			// failure into it, and its text says which interruption it was.
			d.log.Info("calmirror: run interrupted before it finished", "rule", rule.ID, "error", err)
			return
		}
		// A real failure: the engine logged it and recorded it in status.json, so
		// the fail streak is what the next wake-up reads. The scheduler only
		// decides when to try again — but the operator still has to hear about a
		// run that keeps failing, so the transition is announced here, from the
		// row the engine just wrote. The result is the zero one: a failed run did
		// nothing to the target, and the notifier's decision reads the status row.
		sideCtx, cancelSide := context.WithTimeout(context.WithoutCancel(ctx), sideEffectTimeout)
		defer cancelSide()
		d.notify(sideCtx, rule.ID, engine.Result{}, true)
		return
	}

	// Notification and heartbeat outlive the run: they are side effects the
	// operator (and the monitoring) must see even if a shutdown arrives in the
	// same moment.
	sideCtx, cancelSide := context.WithTimeout(context.WithoutCancel(ctx), sideEffectTimeout)
	defer cancelSide()
	d.notify(sideCtx, rule.ID, result, false)
	if err := d.notifier.PingAfterRun(sideCtx, len(enabledRules(d.store.Accounts()))); err != nil {
		d.log.Warn("calmirror: heartbeat failed", "error", err)
	}
}

// notify sends the run's transition message and records that it was sent. The
// marker lives in status.json, which the engine has just written, so the row is
// read back, handed to the notifier, and saved again only when the notifier
// changed it.
//
// failed is passed through, not inferred from the row: a run that failed before
// the engine could write status leaves the previous row in place, and that row
// must not be read as a recovery.
//
// The read-modify-write sits outside the engine's persistence lock: a manual run
// from the UI could save status between the two steps. The window is a few
// microseconds and the cost is one repeated or missed message, never a lost
// copy: the marker is a courtesy of the mirror, not a step of it.
func (d *daemon) notify(ctx context.Context, ruleID string, result engine.Result, failed bool) {
	st, err := status.Load(d.cfg.DataDir)
	if err != nil {
		d.log.Warn("calmirror: status is unreadable, no notification is recorded", "rule", ruleID, "error", err)
		return
	}
	row := st.Rules[ruleID]
	if row == nil {
		row = &status.RuleStatus{}
	}
	before := row.Notified
	d.notifier.OnRun(ctx, ruleID, result, failed, row)
	if row.Notified == before {
		return
	}
	st.Rules[ruleID] = row
	if err := status.Save(d.cfg.DataDir, st); err != nil {
		d.log.Warn("calmirror: could not record the notification", "rule", ruleID, "error", err)
	}
}

// stalled reports the error that makes the process exit so its supervisor can
// restart it: at least one rule is enabled and none of them has succeeded for
// longer than three of its own intervals (§9.8).
//
// The start of this process is a floor for "last success": a restart must not
// exit again immediately because status.json remembers a success from before
// it. Three intervals of this process failing every run is the signal.
func (d *daemon) stalled(st status.Status, rules []store.Rule, started time.Time) error {
	now := d.now()
	for _, rule := range rules {
		interval := d.intervalOf(rule)
		since := started
		succeededSinceStart := false
		if rs := st.Rules[rule.ID]; rs != nil && rs.LastSuccessAt.After(since) {
			since = rs.LastSuccessAt
			succeededSinceStart = true
		}
		if since.After(now) {
			// Clamp a last success that lies in the future: a clock correction put
			// it there, so it is not evidence of progress. Without the clamp
			// now.Sub(since) is negative and the check is disabled for as long as
			// the bad timestamp stands — exactly when the rule is also being run on
			// every wake-up. The process start is the floor, so the rule still gets
			// three intervals of its own before the mirror gives up.
			since = started
			succeededSinceStart = false
		}
		if now.Sub(since) > overdueIntervals*interval {
			return &selfExitError{
				RuleID:    rule.ID,
				Interval:  interval,
				Since:     since,
				Succeeded: succeededSinceStart,
				LastRunAt: lastRunAt(st.Rules[rule.ID]),
			}
		}
	}
	return nil
}

// selfExitError is the reason the process exits on its own. It is a typed error
// — not a log line and not an exit code decided in the scheduler — so that main
// can tell "the mirror cannot make progress" apart from "the command was used
// wrongly" and exit 1 for the supervisor to restart.
type selfExitError struct {
	// RuleID is the rule that has made no progress.
	RuleID string
	// Interval is that rule's interval; the deadline is overdueIntervals of it.
	Interval time.Duration
	// Since is the last success the process knows about, or the moment it
	// started when there is none.
	Since time.Time
	// Succeeded reports whether Since is a real success or the process start.
	Succeeded bool
	// LastRunAt is the last attempt, zero when the rule never ran.
	LastRunAt time.Time
}

func (e *selfExitError) Error() string {
	reason := "has not succeeded since the process started"
	if e.Succeeded {
		reason = "has not succeeded since " + e.Since.UTC().Format(time.RFC3339)
	}
	detail := ""
	if !e.LastRunAt.IsZero() {
		detail = ", last attempt " + e.LastRunAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("calmirror: rule %q %s%s (more than %d intervals of %s): "+
		"exiting so the supervisor can restart the mirror",
		e.RuleID, reason, detail, overdueIntervals, e.Interval)
}

// intervalOf is the interval a rule runs on, falling back to the configured
// default and then to a constant. An unparsable value cannot reach this point
// through config.Load, but a hand-edited accounts.json should still run on the
// default rather than never.
func (d *daemon) intervalOf(rule store.Rule) time.Duration {
	if parsed, err := time.ParseDuration(rule.Interval); err == nil && parsed > 0 {
		return parsed
	}
	if d.cfg.DefaultInterval > 0 {
		return d.cfg.DefaultInterval
	}
	return fallbackInterval
}

// tickInterval is how often the scheduler wakes: the shortest interval among the
// enabled rules, so a rule is never started late by a slower neighbour. With no
// enabled rules it is the configured default, because a rule enabled from the
// admin UI must be picked up without a restart.
func (d *daemon) tickInterval() time.Duration {
	var shortest time.Duration
	for _, rule := range enabledRules(d.store.Accounts()) {
		if interval := d.intervalOf(rule); shortest == 0 || interval < shortest {
			shortest = interval
		}
	}
	if shortest <= 0 {
		shortest = d.intervalOf(store.Rule{})
	}
	return shortest
}

// withJitter spreads a wake-up by ±jitterFraction. A calmer mirror is not a
// worse one, and a crowd of instances must not hit the same server at once.
func withJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return time.Nanosecond
	}
	spread := time.Duration(float64(delay) * jitterFraction)
	if spread <= 0 {
		return delay
	}
	return delay - spread + time.Duration(rand.Int64N(int64(2*spread)+1))
}

// runDeadline is how long one run may take: half its own interval (§9.4), so a
// calendar that stops answering cannot pin the scheduler for a whole period.
func runDeadline(interval time.Duration) time.Duration {
	if interval <= 0 {
		return fallbackInterval / 2
	}
	return interval / 2
}

// due reports whether a rule is ready for a run: it has never succeeded (so the
// first attempt is due), or the interval since its last success has passed.
func due(ruleStatus *status.RuleStatus, interval time.Duration, now time.Time) bool {
	if ruleStatus == nil || ruleStatus.LastSuccessAt.IsZero() {
		return true
	}
	if ruleStatus.LastSuccessAt.After(now) {
		// A success in the future is a clock correction, not progress. Treat it
		// like a rule that never succeeded: the rule is due, and the next finished
		// run writes a timestamp that can be trusted again.
		return true
	}
	return !now.Before(ruleStatus.LastSuccessAt.Add(interval))
}

// enabledRules returns the rules the scheduler is responsible for.
func enabledRules(accounts store.Accounts) []store.Rule {
	rules := make([]store.Rule, 0, len(accounts.Rules))
	for _, rule := range accounts.Rules {
		if rule.Enabled {
			rules = append(rules, rule)
		}
	}
	return rules
}

// lastRunAt is when a rule last ran, or the zero time when it never has.
func lastRunAt(ruleStatus *status.RuleStatus) time.Time {
	if ruleStatus == nil {
		return time.Time{}
	}
	return ruleStatus.LastRunAt
}

// countersLine is the one line that says what a run did.
func countersLine(result engine.Result) string {
	c := result.Counters
	line := fmt.Sprintf("created %d, updated %d, restored %d, adopted %d, deleted %d, skipped %d",
		c.Created, c.Updated, c.Restored, c.Adopted, c.Deleted, c.Skipped)
	if result.Partial {
		line += " (partial)"
	}
	if len(result.Suppressed) > 0 {
		held := make([]string, 0, len(result.Suppressed))
		for _, suppression := range result.Suppressed {
			held = append(held, fmt.Sprintf("%s %d", suppression.Reason, suppression.Count))
		}
		line += " (deletions held back: " + strings.Join(held, ", ") + ")"
	}
	return line
}
