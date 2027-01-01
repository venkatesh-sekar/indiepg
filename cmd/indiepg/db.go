package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/server"
)

var (
	_ dbadmin.Cluster       = (*pg.Manager)(nil)
	_ pgbouncer.RouteSource = (*pg.Manager)(nil)
	_ dbService             = (*dbadmin.Service)(nil)
)

// dbService is what the db commands call; the panel calls the same methods.
type dbService interface {
	List(ctx context.Context) (dbadmin.Envelope[dbadmin.ListData], error)
	Show(ctx context.Context, name string) (dbadmin.Envelope[dbadmin.ShowData], error)
	Create(ctx context.Context, r dbadmin.CreateRequest) (dbadmin.Envelope[dbadmin.CreateData], error)
	Update(ctx context.Context, r dbadmin.UpdateRequest) (dbadmin.Envelope[dbadmin.UpdateData], error)
	AddReadonly(ctx context.Context, r dbadmin.ReadonlyRequest) (dbadmin.Envelope[dbadmin.ReadonlyData], error)
	Rotate(ctx context.Context, r dbadmin.RotateRequest) (dbadmin.Envelope[dbadmin.RotateData], error)
}

// dbCLI holds what the db commands need from the machine, so that tests can
// replace it.
type dbCLI struct {
	statePath, logLevel *string

	stdin          *os.File
	stdout, stderr io.Writer
	euid           func() int
	credentialsDir string
	checkPanel     func(ctx context.Context, statePath string) error
	open           func(ctx context.Context, statePath, logLevel string, locked func(context.Context) error) (dbService, func(), error)
}

func newDBCLI(statePath, logLevel *string) *dbCLI {
	return &dbCLI{
		statePath: statePath, logLevel: logLevel,
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		euid: os.Geteuid, credentialsDir: "/root",
		checkPanel: server.CheckPanelSharesLock, open: openDBService,
	}
}

const readonlyNote = `A read-only login reads tables, views and sequences, and cannot write to tables.
It can still call functions the app made executable, some of which may change
data, and it does not see large objects. Tables with row level security may show
it no rows.`

const poolerNote = `The pooler (PgBouncer) uses transaction pooling: migrations that take advisory
locks, LISTEN/NOTIFY and session settings need a direct connection on the
Postgres port, 5432 by default.`

const passwordNote = `Passwords are never printed. Without --passwords-stdin they are generated and
saved in a new file only root can read, before Postgres is touched; the path is
printed. With --passwords-stdin they are read from standard input as one JSON
object (24 to 128 characters out of A-Z a-z 0-9 . _ ~ -), or asked for without
echo if standard input is a terminal.`

const exitCodeNote = `Exit codes: 0 done, 3 wrong input, 4 refused until confirmed (nothing changed),
5 a system command failed, 8 not found, 9 conflict with what exists, 10 partly
done (run the same command again), 11 busy (try again), 12 the database is still
being created or changed by another run (try again in a few minutes), 1 anything
else.

A command waits up to 30 seconds for its turn (then 11), and up to 60 more for
an interrupted run (then 12): 90 seconds in all, besides its own work.`

func dbCmd(statePath, logLevel *string) *cobra.Command {
	return newDBCLI(statePath, logLevel).command()
}

func (c *dbCLI) command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Create and manage databases and their logins, as the panel does",
		Long: `Create and manage databases and their logins from a root shell or a script. The
commands work on the same databases as the panel, share a lock with it, and are
written to its audit log. To delete a database, use the panel.

Every command that changes something takes --dry-run, which shows the steps and
changes nothing. A change that can disturb a running app is refused until you
repeat a name with --confirm. With --json, standard output holds exactly one JSON
object, for errors too.

--state names the panel's state file. The lock lives next to it, so always use
the same file as the running panel.

` + exitCodeNote,
		Example: `  indiepg db create myapp --pool
  indiepg db list
  indiepg db show myapp --json`,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return core.ValidationError("unknown command %q for \"indiepg db\"", args[0]).WithHint("see indiepg db --help")
			}
			return cmd.Help()
		},
	}
	cmd.AddCommand(c.listCmd(), c.showCmd(), c.createCmd(), c.updateCmd(), c.addReadonlyCmd(), c.rotateCmd())
	return cmd
}

// dbFlags are the flags the db commands have in common.
type dbFlags struct {
	json, dryRun bool
	confirm      string
}

func (f *dbFlags) addReader(cmd *cobra.Command) {
	cmd.SilenceErrors = true
	cmd.Flags().BoolVar(&f.json, "json", false, "print one JSON object instead of text")
}

func (f *dbFlags) addWriter(cmd *cobra.Command, confirm string) {
	f.addReader(cmd)
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "show what would change, and change nothing")
	if confirm != "" {
		cmd.Flags().StringVar(&f.confirm, "confirm", "", confirm)
	}
}

func (c *dbCLI) listCmd() *cobra.Command {
	var f dbFlags
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the databases",
		Long: `List the databases with owner, size, connections and whether the pooler serves
them. STATE is "ready" for a database made by indiepg db create or the panel,
"partial" for one whose creation did not finish, and "foreign" for any other.`,
		Example: "  indiepg db list\n  indiepg db list --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDB(c, cmd, dbRun[dbadmin.ListData]{flags: f, text: textList,
				call: func(ctx context.Context, s dbService, _ bool) (dbadmin.Envelope[dbadmin.ListData], error) {
					return s.List(ctx)
				}})
		},
	}
	f.addReader(cmd)
	return cmd
}

func (c *dbCLI) showCmd() *cobra.Command {
	var f dbFlags
	cmd := &cobra.Command{
		Use:   "show NAME",
		Short: "Show one database: logins, pooler, extensions, read access, last backup",
		Long: `Show one database: its logins, how to connect, extensions, the last backup, and
what its read-only logins cannot read.

` + readonlyNote,
		Example: "  indiepg db show myapp\n  indiepg db show myapp --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDB(c, cmd, dbRun[dbadmin.ShowData]{flags: f, text: textShow,
				call: func(ctx context.Context, s dbService, _ bool) (dbadmin.Envelope[dbadmin.ShowData], error) {
					return s.Show(ctx, args[0])
				}})
		},
	}
	f.addReader(cmd)
	return cmd
}

func (c *dbCLI) createCmd() *cobra.Command {
	var (
		f            dbFlags
		p            = passwordSource{cli: c}
		pool, noApps bool
		extensions   []string
		limit        string
	)
	cmd := &cobra.Command{
		Use:   "create NAME",
		Short: "Create a database with an owner, an app login and a read-only login",
		Long: `Create a database NAME with three roles: NAME_owner owns it and cannot log in,
NAME_app is for the app, NAME_readonly is for reports and people.

If an earlier run stopped half way, the same command finishes it. For a database
that is finished already it checks the passwords and applies only the options you
give; those that can disturb a running app need --confirm NAME.

` + readonlyNote + `

` + poolerNote + `

` + passwordNote + `

The connection limit does not hold back superusers.`,
		Example: `  indiepg db create myapp
  indiepg db create myapp --pool --extension pgcrypto --connection-limit 50
  indiepg db create myapp --pool --dry-run
  printf '{"app":"%s","readonly":"%s"}' "$APP" "$RO" |
    indiepg db create myapp --passwords-stdin --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			r := dbadmin.CreateRequest{Database: name, Pool: pool, Extensions: extensions, Confirm: f.confirm}
			var err error
			if r.ConnectionLimit, err = parseLimit(limit); err != nil {
				return err
			}
			if noApps {
				r.AppSchemas = new(bool)
			}
			p.database, p.defaultFile = name, "indiepg-"+name+"-app-credentials.json"
			p.keys = []passwordKey{{"app", name + "_app"}, {"readonly", name + "_readonly"}}
			return runDB(c, cmd, dbRun[dbadmin.CreateData]{flags: f, writes: true, passwords: &p, text: textCreate,
				call: func(ctx context.Context, s dbService, dryRun bool) (dbadmin.Envelope[dbadmin.CreateData], error) {
					r.DryRun = dryRun
					r.Passwords = p.app
					return s.Create(ctx, r)
				}})
		},
	}
	f.addWriter(cmd, "the database name, for a change to a finished database that can disturb its app")
	p.addFlags(cmd)
	cmd.Flags().BoolVar(&pool, "pool", false, "also serve the database through the pooler, which must be enabled in the panel")
	cmd.Flags().StringArrayVar(&extensions, "extension", nil, "install this extension (repeat for more)")
	cmd.Flags().StringVar(&limit, "connection-limit", "", "most connections to the database at a time, or \"none\"")
	cmd.Flags().BoolVar(&noApps, "no-app-schemas", false, "do not let the app login create schemas")
	return cmd
}

func (c *dbCLI) updateCmd() *cobra.Command {
	var (
		f                       dbFlags
		r                       dbadmin.UpdateRequest
		limit, pool, appSchemas string
	)
	cmd := &cobra.Command{
		Use:   "update NAME",
		Short: "Change a database: extensions, limit, pooler, schemas, read access, owner",
		Long: `Change a database. Give at least one option; what is already as asked for is left
alone. Works for databases made by hand too.

--repair-read-access lets every read-only login read what it cannot read yet, now
and later. You need it once after a role that never created anything before
starts to create tables or schemas. It leaves out a login that nothing proves to
belong to this database: one from before indiepg marked its logins, or one whose
own database was deleted.

--adopt-login LOGIN makes such a login a read-only login of this database. It
keeps its password, so do it only if you know who has that. It is refused for a
login that belongs to another database or can do more than read.

` + readonlyNote + `

` + poolerNote + `

The connection limit does not hold back superusers.`,
		Example: `  indiepg db update myapp --add-extension pgcrypto
  indiepg db update myapp --repair-read-access
  indiepg db update myapp --adopt-login myapp_reports --confirm myapp
  indiepg db update myapp --pool off --dry-run
  indiepg db update myapp --pool off --confirm myapp`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r.Database, r.Confirm = args[0], f.confirm
			var err error
			if r.ConnectionLimit, err = parseLimit(limit); err != nil {
				return err
			}
			if r.Pool, err = parseSwitch("--pool", pool, cmd.Flags().Changed("pool")); err != nil {
				return err
			}
			if r.AppSchemas, err = parseSwitch("--app-schemas", appSchemas, cmd.Flags().Changed("app-schemas")); err != nil {
				return err
			}
			if cmd.Flags().Changed("owner") && r.Owner == "" {
				return core.ValidationError("--owner needs the name of a role")
			}
			if cmd.Flags().Changed("adopt-login") && r.AdoptLogin == "" {
				return core.ValidationError("--adopt-login needs the name of a login")
			}
			return runDB(c, cmd, dbRun[dbadmin.UpdateData]{flags: f, writes: true, text: textUpdate,
				call: func(ctx context.Context, s dbService, dryRun bool) (dbadmin.Envelope[dbadmin.UpdateData], error) {
					r.DryRun = dryRun
					return s.Update(ctx, r)
				}})
		},
	}
	f.addWriter(cmd, "the value the command asks for, for a change that can disturb a running app")
	cmd.Flags().StringArrayVar(&r.AddExtensions, "add-extension", nil, "install this extension (repeat for more)")
	cmd.Flags().StringVar(&limit, "connection-limit", "", "most connections to the database at a time, or \"none\"")
	cmd.Flags().StringVar(&pool, "pool", "", "serve the database through the pooler: on or off")
	cmd.Flags().StringVar(&appSchemas, "app-schemas", "", "let the app login create schemas: on or off")
	cmd.Flags().BoolVar(&r.RepairReadAccess, "repair-read-access", false, "add the grants its read-only logins lack")
	cmd.Flags().StringVar(&r.AdoptLogin, "adopt-login", "", "make an existing login a read-only login of this database (needs --confirm)")
	cmd.Flags().StringVar(&r.Owner, "owner", "", "give the database to this existing role")
	return cmd
}

func (c *dbCLI) addReadonlyCmd() *cobra.Command {
	var (
		f     dbFlags
		p     = passwordSource{cli: c}
		login string
	)
	cmd := &cobra.Command{
		Use:   "add-readonly NAME",
		Short: "Add a login that can read the whole database",
		Long: `Add a login that can read every schema of the database NAME, now and later.
Running it again with the same password adds the grants the login may lack.

` + readonlyNote + `

` + passwordNote,
		Example: `  indiepg db add-readonly myapp
  indiepg db add-readonly myapp --login myapp_reports
  printf '{"readonly":"%s"}' "$RO" |
    indiepg db add-readonly myapp --login myapp_reports --passwords-stdin --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("login") && login == "" {
				return core.ValidationError("--login needs a name")
			}
			if login == "" {
				login = args[0] + "_readonly"
			}
			p.database, p.defaultFile = args[0], "indiepg-"+args[0]+"-"+login+"-credentials.json"
			p.keys = []passwordKey{{"readonly", login}}
			return runDB(c, cmd, dbRun[dbadmin.ReadonlyData]{flags: f, writes: true, passwords: &p, text: textReadonly,
				call: func(ctx context.Context, s dbService, dryRun bool) (dbadmin.Envelope[dbadmin.ReadonlyData], error) {
					return s.AddReadonly(ctx, dbadmin.ReadonlyRequest{Database: args[0], Login: login, DryRun: dryRun,
						Password: p.single("readonly")})
				}})
		},
	}
	f.addWriter(cmd, "")
	p.addFlags(cmd)
	cmd.Flags().StringVar(&login, "login", "", "name of the login (default NAME_readonly)")
	return cmd
}

func (c *dbCLI) rotateCmd() *cobra.Command {
	var (
		f dbFlags
		p = passwordSource{cli: c, replaces: true}
	)
	cmd := &cobra.Command{
		Use:   "rotate-password LOGIN",
		Short: "Give a login a new password, in Postgres and in the pooler",
		Long: `Give a login a new password, in Postgres and in the pooler. Whatever uses the
login needs the new password for new connections; there is no time during which
both work. For a pooled login, open connections through the pooler may drop and
new ones may be refused for a short time. Needs --confirm LOGIN.

If it stops half way (exit code 10), Postgres has the new password and the pooler
may not. Run it again with the same password on standard input, or with --resume
to use the saved file, and it finishes.

` + passwordNote,
		Example: `  indiepg db rotate-password myapp_app --dry-run
  indiepg db rotate-password myapp_app --confirm myapp_app
  indiepg db rotate-password myapp_app --confirm myapp_app --resume
  printf '{"password":"%s"}' "$NEW" |
    indiepg db rotate-password myapp_app --confirm myapp_app --passwords-stdin --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p.defaultFile = "indiepg-" + args[0] + "-credentials.json"
			p.keys = []passwordKey{{"password", args[0]}}
			return runDB(c, cmd, dbRun[dbadmin.RotateData]{flags: f, writes: true, passwords: &p, text: textRotate,
				call: func(ctx context.Context, s dbService, dryRun bool) (dbadmin.Envelope[dbadmin.RotateData], error) {
					return s.Rotate(ctx, dbadmin.RotateRequest{Login: args[0], Confirm: f.confirm, DryRun: dryRun,
						Found: func(l dbmodel.Login) { p.login = l }, Password: p.single("password")})
				}})
		},
	}
	f.addWriter(cmd, "the login name")
	p.addFlags(cmd)
	cmd.Flags().BoolVar(&p.resume, "resume", false, "finish an earlier rotation with the password in its credentials file")
	cmd.MarkFlagsMutuallyExclusive("resume", "passwords-stdin")
	return cmd
}

// parseLimit reads a connection limit; "" means the flag was not given.
func parseLimit(s string) (*int, error) {
	n := -1
	switch s {
	case "":
		return nil, nil
	case "none":
	default:
		var err error
		if n, err = strconv.Atoi(s); err != nil || n < 1 {
			return nil, core.ValidationError("--connection-limit must be a number from 1, or \"none\"")
		}
	}
	return &n, nil
}

func parseSwitch(flag, value string, given bool) (*bool, error) {
	if !given {
		return nil, nil
	}
	if value != "on" && value != "off" {
		return nil, core.ValidationError("%s must be \"on\" or \"off\"", flag)
	}
	on := value == "on"
	return &on, nil
}

// dbRun is one db command after its flags were read.
type dbRun[T any] struct {
	flags     dbFlags
	writes    bool
	passwords *passwordSource
	call      func(ctx context.Context, s dbService, dryRun bool) (dbadmin.Envelope[T], error)
	text      func(w io.Writer, d *T)
}

// changeLimit ends a change that hangs, for example behind a lock somebody holds in
// Postgres: it would keep everybody else waiting, and signals no longer stop it. The
// panel's limit for the same changes is as long.
const changeLimit = 15 * time.Minute

// runDB checks that the command may run here, runs it and prints the answer. An
// error it returns without having printed it is printed by execute.
func runDB[T any](c *dbCLI, cmd *cobra.Command, r dbRun[T]) error {
	if c.euid() != 0 {
		return core.ValidationError("indiepg db must run as root").WithHint("run it with sudo")
	}
	// Opening the store would create the file, and the lock lives next to it.
	if info, err := os.Stat(*c.statePath); err != nil || !info.Mode().IsRegular() {
		return core.ValidationError("there is no panel state file at %s", *c.statePath).
			WithHint("install indiepg first, or give the file the panel uses with --state")
	}

	var changing atomic.Bool
	ctx, stop := c.signals(cmd.Context(), r.writes && !r.flags.dryRun, &changing)
	defer stop()
	if r.writes {
		if err := c.checkPanel(ctx, *c.statePath); err != nil {
			if !r.flags.dryRun {
				return err
			}
			_, _ = fmt.Fprintln(c.stderr, "Warning: without --dry-run this would be refused:", messageOf(err))
		}
	}
	if r.passwords != nil && !r.flags.dryRun {
		r.passwords.started = &changing
		if err := r.passwords.read(ctx); err != nil {
			return err
		}
	}
	// Typing passwords and waiting for the lock take time, and a panel of another
	// version may have been started meanwhile. So it is looked for again then.
	locked := func(ctx context.Context) error { return c.checkPanel(ctx, *c.statePath) }
	svc, closeAll, err := c.open(ctx, *c.statePath, *c.logLevel, locked)
	if err != nil {
		return err
	}
	defer closeAll()
	if r.writes && !r.flags.dryRun {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, changeLimit)
		defer cancel()
	}

	env, err := r.call(ctx, svc, r.flags.dryRun)
	if err == nil && r.passwords != nil && !r.flags.dryRun {
		if err := r.passwords.finish(); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "Warning: the passwords are saved, but %s could not be marked as finished: %s\n", r.passwords.used, messageOf(err))
		}
	}
	if r.flags.json {
		printJSON(c.stdout, env)
		return answered(env.Error, err)
	}
	if err != nil && env.Confirm != nil && !r.flags.dryRun && core.CodeOf(err) == core.CodeSafety {
		// Show what the confirmation is for.
		if preview, perr := r.call(ctx, svc, true); perr == nil {
			printText(c, preview, r.text)
		}
	}
	printText(c, env, r.text)
	return answered(env.Error, err)
}

// signals returns a context that Ctrl-C and SIGTERM cancel, but not once the
// command has begun to change something: stopping between Postgres and the pooler
// would leave the app locked out. A closed terminal or pipe must not stop a
// writing command at all. Commands it starts inherit that, which is wanted.
func (c *dbCLI) signals(parent context.Context, writes bool, changing *atomic.Bool) (context.Context, func()) {
	if writes {
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	}
	ctx, cancel := context.WithCancel(parent)
	got := make(chan os.Signal, 1)
	signal.Notify(got, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-got:
			}
			if changing.Load() {
				_, _ = fmt.Fprintln(c.stderr, "The change has begun; finishing it.")
				continue
			}
			cancel()
			return
		}
	}()
	return ctx, func() { signal.Stop(got); cancel() }
}

// openDBService connects to Postgres the way the panel does, but never sets the
// access up: that edits pg_hba.conf, which is the panel's business. The service asks
// locked before each change, once it holds the lock.
func openDBService(ctx context.Context, statePath, logLevel string, locked func(context.Context) error) (dbService, func(), error) {
	log, st, err := openFoundation(statePath, logLevel)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Load(ctx, st)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	runner := exec.NewOSRunner(log, false)
	cluster := pg.New(pg.Options{Runner: runner, Config: cfg, Logger: log})
	closeAll := func() { cluster.Close(); _ = st.Close() }
	if err := cluster.Connect(ctx); err != nil {
		closeAll()
		return nil, nil, core.ExecError("cannot connect to the local PostgreSQL").Wrap(err).
			WithHint("check that PostgreSQL runs, and that the panel was started at least once: systemctl start indiepg")
	}
	port := 0
	if s, err := cluster.Port(ctx); err == nil {
		port, _ = strconv.Atoi(s)
	}
	// The command may have to wait for its turn now, and an app may need the connections.
	cluster.ReleaseIdle()
	pooler := dbadmin.NewPooler(pgbouncer.New(pgbouncer.Options{Runner: runner, Logger: log}), cluster, st)
	return dbadmin.New(dbadmin.Options{
		Cluster: cluster, Pooler: pooler, Store: st,
		Actor: dbadmin.ActorCLI, LockPath: oplock.Path(statePath), PGPort: port,
		Locked: locked, Sessions: dbadmin.SessionsFromPool(cluster.PrivPool), Logger: log,
	}), closeAll, nil
}

// answeredError is an error that was printed already. It carries the code the
// answer shows, so that the exit code always matches it.
type answeredError struct {
	error
	code core.Code
}

func (e answeredError) Unwrap() error { return e.error }

func answered(p *dbadmin.Problem, err error) error {
	if err == nil {
		return nil
	}
	if p == nil {
		return answeredError{err, core.CodeOf(err)}
	}
	return answeredError{err, p.Code}
}

// execute runs the command line and returns the exit code. Cobra finds some
// mistakes before a command runs (an unknown flag, a missing argument); for the
// db commands those are answered here, in the promised form.
func execute(root *cobra.Command, args []string, stdout, stderr io.Writer) int {
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	var done answeredError
	if errors.As(err, &done) {
		return exitCodeOf(done.code)
	}
	name, ok := dbCommandName(cmd)
	if !ok {
		return exitCode(err)
	}
	var known *core.Error
	if !errors.As(err, &known) {
		err = core.ValidationError("%s", err.Error()).WithHint("see indiepg " + name + " --help")
	}
	env := dbadmin.Failure(name, hasFlag(args, "--dry-run"), err)
	if hasFlag(args, "--json") {
		printJSON(stdout, env)
	} else {
		printProblem(stderr, env.Error)
	}
	return exitCodeOf(env.Error.Code)
}

// dbCommandName returns "db create" for that command, and false for a command
// outside of db.
func dbCommandName(cmd *cobra.Command) (string, bool) {
	name := cmd.Name()
	for p := cmd; p.HasParent(); p = p.Parent() {
		if p.Name() == "db" && !p.Parent().HasParent() {
			return name, true
		}
		if p.Parent().HasParent() {
			name = p.Parent().Name() + " " + name
		}
	}
	return "", false
}

// hasFlag looks for a boolean flag in raw arguments, for when parsing failed.
func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == flag || a == flag+"=true" {
			return true
		}
	}
	return false
}

func (c *dbCLI) credentialsPath(given, name string) (string, error) {
	if given == "" {
		// A role made by hand can have any character in its name.
		return filepath.Join(c.credentialsDir, strings.ReplaceAll(name, "/", "_")), nil
	}
	path, err := filepath.Abs(given)
	if err != nil {
		return "", core.ValidationError("--credentials-file is not a usable path")
	}
	return path, nil
}
