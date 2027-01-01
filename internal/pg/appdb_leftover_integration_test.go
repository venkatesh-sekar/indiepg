//go:build integration

package pg

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// childRunEnv makes the test binary do one thing and exit, so that a test can
// kill a run the way it happens in real life.
const childRunEnv = "INDIEPG_TEST_CHILD_RUN"

// childRun creates an app, or makes one of changes to it. After every step of
// creating it, the child prints the step's name and waits for a line.
type childRun struct {
	Spec            dbmodel.AppSpec
	App, Readonly   string
	Change          string
	Login, Password string
	Limit           int
	AppSchemas      bool
}

// changes are the things a command does to a finished app.
var changes = map[string]func(ctx context.Context, m *Manager, c childRun) error{
	stepReadonlyLogin: func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.EnsureReadonly(ctx, c.Spec.Database, c.Login, dbmodel.Password(c.Password))
		return err
	},
	stepReadAccess: func(ctx context.Context, m *Manager, c childRun) error {
		_, _, err := m.RepairReadAccess(ctx, c.Spec.Database, false)
		return err
	},
	stepExtension: func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.AddExtension(ctx, c.Spec.Database, "hstore")
		return err
	},
	stepConnectionLimit: func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.SetConnectionLimit(ctx, c.Spec.Database, c.Limit)
		return err
	},
	"app_schemas": func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.SetAppSchemas(ctx, c.Spec.Database, c.Spec.App, c.AppSchemas)
		return err
	},
	"owner": func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.SetDatabaseOwner(ctx, c.Spec.Database, c.Login)
		return err
	},
	"delete": func(ctx context.Context, m *Manager, c childRun) error {
		ctx, err := m.Settle(ctx, c.Spec.Database)
		if err != nil {
			return err
		}
		plan, err := m.PlanDeletion(ctx, c.Spec.Database)
		if err != nil {
			return err
		}
		if plan.Exists {
			if err := m.DropPlanned(ctx, plan, c.Spec.Database, nil, plan.DeleteLogins); err != nil {
				return err
			}
		}
		return m.DropLeftLogins(ctx, c.Spec.Database, plan.DeleteLogins)
	},
	"password": func(ctx context.Context, m *Manager, c childRun) error {
		_, err := m.SetLoginPassword(ctx, c.Login, dbmodel.Password(c.Password))
		return err
	},
}

func runInChild(sock, arg string) int {
	err := func() error {
		var c childRun
		if err := json.Unmarshal([]byte(arg), &c); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m := testManager(sock)
		if err := m.Connect(ctx); err != nil {
			return err
		}
		if c.Change != "" {
			return changes[c.Change](ctx, m, c)
		}
		in := bufio.NewReader(os.Stdin)
		m.afterAppStep = func(step string) error {
			fmt.Println(step)
			_, err := in.ReadString('\n')
			return err
		}
		_, err := m.EnsureApp(ctx, c.Spec, dbmodel.AppPasswords{App: dbmodel.Password(c.App), Readonly: dbmodel.Password(c.Readonly)})
		return err
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// killDuring starts creating s in another process and kills that process while
// step is waiting for a lock on table. The server keeps working on what it was
// told until the returned function lets go of the lock.
func killDuring(t *testing.T, s dbmodel.AppSpec, pw dbmodel.AppPasswords, step, table string) (letGo func()) {
	t.Helper()
	child, stderr := newChild(t, childRun{Spec: s, App: pw.App.Reveal(), Readonly: pw.Readonly.Reveal()})
	stdin, err := child.StdinPipe()
	require.NoError(t, err)
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	steps := allSteps()
	before := "" // the step in front of the one to interrupt
	for i, name := range steps[1:] {
		if name == step {
			before = steps[i]
		}
	}

	var holder *pgx.Conn
	hold := func() {
		database := "postgres"
		if before != "" && before != stepOwnerRole {
			database = s.Database
		}
		holder = holding(t, database, table)
	}
	if before == "" {
		hold()
	}
	require.NoError(t, child.Start())
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	if before != "" {
		for lines := bufio.NewScanner(stdout); ; {
			require.True(t, lines.Scan(), "the child ended early: %s", stderr)
			if lines.Text() == before {
				hold()
			}
			_, err := io.WriteString(stdin, "\n")
			require.NoError(t, err)
			if lines.Text() == before {
				break
			}
		}
	}
	return killWaiting(t, child, holder)
}

func newChild(t *testing.T, c childRun) (child *osexec.Cmd, stderr *strings.Builder) {
	t.Helper()
	arg, err := json.Marshal(c)
	require.NoError(t, err)
	child, stderr = osexec.Command(os.Args[0]), &strings.Builder{}
	child.Env = append(os.Environ(), childRunEnv+"="+string(arg))
	child.Stderr = stderr
	return child, stderr
}

// holding returns a connection that keeps everybody else from writing to table.
func holding(t *testing.T, database, table string) *pgx.Conn {
	t.Helper()
	holder := connectAs(t, "postgres", database)
	mustExec(t, holder, "BEGIN", "LOCK TABLE pg_catalog."+table+" IN SHARE ROW EXCLUSIVE MODE")
	return holder
}

// killWaiting kills the child once the server waits for holder on its behalf.
func killWaiting(t *testing.T, child *osexec.Cmd, holder *pgx.Conn) (letGo func()) {
	t.Helper()
	watcher := connectAs(t, "postgres", "postgres")
	require.Eventually(t, func() bool { return isWaitedFor(watcher, holder) },
		30*time.Second, 20*time.Millisecond, "the child never waited; it said: %s", child.Stderr)
	require.NoError(t, child.Process.Kill())
	return func() { mustExec(t, holder, "ROLLBACK") }
}

// killChange is killDuring for one of changes. The table is the one in database.
func killChange(t *testing.T, c childRun, database, table string) (letGo func()) {
	t.Helper()
	holder := holding(t, database, table)
	child, _ := newChild(t, c)
	require.NoError(t, child.Start())
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	return killWaiting(t, child, holder)
}

// isWaitedFor reports, over conn, whether another client waits for a lock that
// holder has. The server's own workers (autovacuum) may wait for it too; they are
// not the run the test is about.
func isWaitedFor(conn, holder *pgx.Conn) (waited bool) {
	_ = conn.QueryRow(context.Background(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE backend_type = 'client backend' AND $1::int = ANY (pg_blocking_pids(pid)))",
		holder.PgConn().PID()).Scan(&waited)
	return waited
}

// blockedOn names, for each step, a catalog table that the step has to write to.
var blockedOn = map[string]string{
	stepOwnerRole:            "pg_shdescription",
	stepDatabase:             "pg_shdepend",
	stepLogins:               "pg_shdescription",
	stepPanelRead:            "pg_default_acl",
	stepExtension + "citext": "pg_extension",
	stepConnectionLimit:      "pg_database",
	stepFinish:               "pg_shdescription",
}

// The server goes on with a statement after the run that sent it was killed. The
// next run has to come to terms with that.
func TestEnsureApp_FinishesAfterAKilledRun_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	for _, step := range allSteps() {
		t.Run(step, func(t *testing.T) {
			s, pw := testApp(t)
			letGo := killDuring(t, s, pw, step, blockedOn[step])
			timer := time.AfterFunc(1500*time.Millisecond, letGo)
			defer timer.Stop()

			// Until the last step the passwords may change between the runs.
			if step != stepFinish {
				pw = dbmodel.AppPasswords{App: "second-app-password", Readonly: "second-read-password"}
			}
			steps, err := m.EnsureApp(ctx, s, pw)
			require.NoError(t, err)
			var names []string
			for _, st := range steps {
				names = append(names, st.Name)
				require.NotEqual(t, statusFailed, st.Status, st.Name)
			}
			require.Equal(t, allSteps(), names)
			status, err := m.InspectApp(ctx, s, &pw)
			require.NoError(t, err)
			require.Equal(t, dbmodel.AppStatus{State: dbmodel.StateReady}, status)
			require.True(t, core.ScramMatches(verifierOf(t, super, s.App), pw.App.Reveal()))
			require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
			require.NoError(t, loginWorks(t, s.Database, s.Readonly, pw.Readonly.Reveal()))
		})
	}
}

func TestEnsureApp_LeftoverTakesTooLong_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	for _, step := range []string{stepDatabase, stepLogins} {
		t.Run(step, func(t *testing.T) {
			s, pw := testApp(t)
			letGo := killDuring(t, s, pw, step, blockedOn[step])
			m.leftoverWait = 600 * time.Millisecond
			start := time.Now()
			steps, err := m.EnsureApp(ctx, s, pw)
			m.leftoverWait = defaultLeftoverWait
			requireCode(t, codeInProgress, err)
			require.Less(t, time.Since(start), 20*time.Second)
			require.Empty(t, steps)
			require.NotContains(t, err.Error(), "SQLSTATE")
			var e *core.Error
			require.ErrorAs(t, err, &e)
			require.Contains(t, e.Hint, "run the same command again")
			require.Contains(t, e.Hint, runSessionName(s.Database))
			require.Equal(t, 1, one[int](t, super,
				"SELECT count(*)::int FROM pg_stat_activity WHERE application_name = $1", runSessionName(s.Database)))

			letGo()
			_, err = m.EnsureApp(ctx, s, pw)
			require.NoError(t, err)
			status, err := m.InspectApp(ctx, s, &pw)
			require.NoError(t, err)
			require.Equal(t, dbmodel.AppStatus{State: dbmodel.StateReady}, status)
		})
	}
}

// Somebody else creates the database after the run has looked. Only the owner
// role tells whose it is.
func TestEnsureApp_DatabaseAppearsMeanwhile_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	for _, tc := range []struct {
		name      string
		committed bool // before our own statement, or while it waits
		ours      bool // owned by the app's owner role
	}{
		{"foreign, committed", true, false},
		{"foreign, uncommitted", false, false},
		{"ours, committed", true, true},
		{"ours, uncommitted", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pw := testApp(t)
			create, owner := "CREATE DATABASE "+s.Database, "postgres"
			if tc.ours {
				create, owner = create+" OWNER "+s.Owner, s.Owner
			}
			other, watcher := connectAs(t, "postgres", "postgres"), connectAs(t, "postgres", "postgres")
			created := make(chan error, 1)
			m.afterAppStep = func(step string) error {
				if step != stepOwnerRole {
					return nil
				}
				m.afterAppStep = nil
				if tc.committed {
					mustExec(t, other, create)
					created <- nil
					return nil
				}
				holder := connectAs(t, "postgres", "postgres")
				mustExec(t, holder, "BEGIN", "LOCK TABLE pg_catalog.pg_shdepend IN SHARE ROW EXCLUSIVE MODE")
				go func() { _, err := other.Exec(context.Background(), create); created <- err }()
				require.Eventually(t, func() bool { return isWaitedFor(super, holder) }, 20*time.Second, 20*time.Millisecond)
				go func() {
					// Our own CREATE DATABASE now waits for the other one.
					for i := 0; i < 500 && !isWaitedFor(watcher, other); i++ {
						time.Sleep(20 * time.Millisecond)
					}
					_, _ = holder.Exec(context.Background(), "ROLLBACK")
				}()
				return nil
			}
			steps, err := m.EnsureApp(ctx, s, pw)
			m.afterAppStep = nil
			require.NoError(t, <-created)
			require.Equal(t, owner, one[string](t, super, "SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = $1", s.Database))
			if tc.ours {
				require.NoError(t, err)
				require.Len(t, steps, len(allSteps()))
				got := statuses(steps)
				require.Equal(t, statusDone, got[stepOwnerRole], "taken by this run, in its first pass")
				require.Equal(t, statusUnchanged, got[stepDatabase], "taken by somebody else")
				require.Equal(t, statusDone, got[stepFinish])
				return
			}
			requireCode(t, core.CodeConflict, err)
			require.ErrorContains(t, err, "database "+s.Database)
			require.Equal(t, map[string]string{stepOwnerRole: statusDone, stepDatabase: statusFailed}, statuses(steps))
			require.Zero(t, one[int](t, super, "SELECT count(*)::int FROM pg_roles WHERE rolname IN ($1, $2)", s.App, s.Readonly))
			require.Zero(t, one[int](t, super,
				"SELECT count(*)::int FROM pg_database d, aclexplode(d.datacl) a WHERE d.datname = $1 AND a.grantee = $2::regrole", s.Database, s.Owner))
		})
	}
}

// Anyone can name a session like ours; that must not hold up a run.
func TestAwaitLeftover_IgnoresOtherUsers_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	s, _ := testApp(t)
	stranger := s.Database + "_stranger"
	mustExec(t, connectAs(t, "postgres", "postgres"), "CREATE ROLE "+stranger+" LOGIN")
	dropAfter(t, nil, []string{stranger})
	m.leftoverWait = 0
	name := func(user string) *pgx.Conn {
		conn := connectAs(t, user, "postgres")
		mustExec(t, conn, "SET application_name = "+core.QuoteLiteral(runSessionName(s.Database)))
		return conn
	}
	name(stranger)
	require.NoError(t, m.awaitLeftover(ctx, s.Database))
	conn := name(AdminRole)
	requireCode(t, codeInProgress, m.awaitLeftover(ctx, s.Database))
	require.NoError(t, m.awaitLeftover(ctx, s.Database+"x"), "another database")
	require.NoError(t, conn.Close(ctx))
	require.Eventually(t, func() bool { return m.awaitLeftover(ctx, s.Database) == nil }, 10*time.Second, 50*time.Millisecond)
}

// The same for the changes to a finished app: a run is killed in the middle of
// one, and the next run starts at once.
func TestChanges_FinishAfterAKilledRun_Integration(t *testing.T) {
	m := integrationManager(t)
	super := connectAs(t, "postgres", "postgres")
	const first, second, before = "first-password-0123456789", "second-password-0123456789", ""
	for _, tc := range []struct {
		name, change, table string
		shared              bool   // the table belongs to the whole server
		password            string // of the second run; before is the one the login had
		conflict            bool
	}{
		{"read-only login", stepReadonlyLogin, "pg_shdescription", true, first, false},
		{"read-only login, another password", stepReadonlyLogin, "pg_shdescription", true, second, true},
		{"read access", stepReadAccess, "pg_class", false, "", false},
		{"extension", stepExtension, "pg_extension", false, "", false},
		{"connection limit", stepConnectionLimit, "pg_database", true, "", false},
		{"connection limit, back again", stepConnectionLimit, "pg_database", true, "", false},
		{"app schemas", "app_schemas", "pg_database", true, "", false},
		{"app schemas, back again", "app_schemas", "pg_database", true, "", false},
		{"owner", "owner", "pg_database", true, "", false},
		{"owner, reading again", "owner", "pg_default_acl", false, "", false},
		{"password", "password", "pg_authid", true, first, false},
		{"password, another one", "password", "pg_authid", true, second, false},
		{"password, back again", "password", "pg_authid", true, before, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			s, pw := testApp(t)
			_, err := m.EnsureApp(ctx, s, pw)
			require.NoError(t, err)
			inApp := connectAs(t, "postgres", s.Database)
			c := childRun{Spec: s, Change: tc.change, Login: s.Database + "_other", Password: first, Limit: 17, AppSchemas: !s.AppSchemas}
			switch tc.change {
			case stepReadonlyLogin:
				dropAfter(t, nil, []string{c.Login})
			case stepReadAccess:
				mustExec(t, inApp, "CREATE TABLE public.notes (id int)", "REVOKE ALL ON public.notes FROM "+s.Readonly)
			case "owner":
				mustExec(t, inApp, "CREATE ROLE "+c.Login, "CREATE TABLE public.notes (id int)")
				dropAfter(t, []string{s.Database}, []string{c.Login})
			case "password":
				c.Login = s.App
			}
			database := s.Database
			if tc.shared {
				database = "postgres"
			}
			letGo := killChange(t, c, database, tc.table)

			c.Password = tc.password
			if strings.HasSuffix(tc.name, "back again") {
				c.Password, c.Limit, c.AppSchemas = pw.App.Reveal(), *s.ConnectionLimit, s.AppSchemas
			}
			m.leftoverWait = 300 * time.Millisecond
			start := time.Now()
			err = changes[tc.change](ctx, m, c)
			m.leftoverWait = defaultLeftoverWait
			requireCode(t, codeInProgress, err)
			require.Less(t, time.Since(start), 10*time.Second)

			timer := time.AfterFunc(1500*time.Millisecond, letGo)
			defer timer.Stop()
			err = changes[tc.change](ctx, m, c)
			if tc.conflict {
				requireCode(t, core.CodeConflict, err)
				c.Password = first // the one that the first run set stays
			} else {
				require.NoError(t, err)
			}
			switch tc.change {
			case stepReadonlyLogin:
				require.NoError(t, loginWorks(t, s.Database, c.Login, c.Password))
				_, coverage, err := m.RepairReadAccess(ctx, s.Database, true)
				require.NoError(t, err)
				require.Len(t, coverage, 3)
				for _, r := range coverage {
					require.Zero(t, r.Unreadable, r.Login)
				}
			case stepReadAccess:
				steps, _, err := m.RepairReadAccess(ctx, s.Database, true)
				require.NoError(t, err)
				require.NotContains(t, statuses(steps), statusPlanned)
				require.True(t, one[bool](t, inApp, "SELECT has_table_privilege($1::text, 'public.notes', 'SELECT')", s.Readonly))
			case stepExtension:
				require.Equal(t, 1, one[int](t, inApp, "SELECT count(*)::int FROM pg_extension WHERE extname = 'hstore'"))
			case stepConnectionLimit:
				require.Equal(t, c.Limit, one[int](t, super, "SELECT datconnlimit::int FROM pg_database WHERE datname = $1", s.Database))
			case "app_schemas":
				require.Equal(t, c.AppSchemas, one[bool](t, super, "SELECT has_database_privilege($1::text, $2::text, 'CREATE')", s.App, s.Database))
			case "owner":
				require.Equal(t, []string{c.Login, c.Login}, one[[]string](t, inApp, `SELECT ARRAY[
					(SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = current_database()),
					(SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'public.notes'::regclass)]`))
				require.True(t, one[bool](t, inApp, "SELECT has_table_privilege($1::text, 'public.notes', 'SELECT')", s.Readonly))
			case "password":
				require.NoError(t, loginWorks(t, s.Database, c.Login, c.Password))
				for _, old := range []string{pw.App.Reveal(), first, second} {
					if old != c.Password {
						require.Error(t, loginWorks(t, s.Database, c.Login, old))
					}
				}
			}
			require.Zero(t, one[int](t, super, "SELECT count(*)::int FROM pg_stat_activity WHERE application_name LIKE 'indiepg-%-%' AND pid <> pg_backend_pid()"+
				" AND usename = 'postgres'"), "nothing is left running")
		})
	}
}

// meddler lets something happen in front of the scripts that contain match.
type meddler struct {
	exec.Runner
	match  string
	before func(try int) (fail bool)
	tries  int
	lost   bool // the first answer does not arrive
}

func (r *meddler) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if strings.Contains(spec.Stdin, r.match) {
		if r.tries++; r.before(r.tries) {
			spec.Stdin = "SELECT 1/0;\n" + spec.Stdin
		}
	}
	res, err := r.Runner.Run(ctx, spec)
	if r.lost && r.tries == 1 && err == nil && strings.Contains(spec.Stdin, r.match) {
		return exec.RunResult{}, core.ExecError("the connection was lost")
	}
	return res, err
}

func meddle(t *testing.T, m *Manager, match string, before func(try int) (fail bool)) *meddler {
	t.Helper()
	r := &meddler{Runner: m.runner, match: match, before: before}
	m.runner = r
	t.Cleanup(func() { m.runner = r.Runner })
	return r
}

// A step that cannot work is tried twice, and then the error is its own.
func TestFailingStep_IsTriedTwice_Integration(t *testing.T) {
	m := integrationManager(t)
	for _, tc := range []struct{ name, change, match string }{
		{"new app", "", "CREATE ROLE"},
		{"read-only login", stepReadonlyLogin, "CREATE ROLE"},
		{"read access", stepReadAccess, "GRANT SELECT"},
		{"extension", stepExtension, "CREATE EXTENSION"},
		{"connection limit", stepConnectionLimit, "CONNECTION LIMIT"},
		{"app schemas", "app_schemas", "CREATE ON DATABASE"},
		{"owner", "owner", "OWNER TO"},
		{"password", "password", "PASSWORD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			s, pw := testApp(t)
			create := func(ctx context.Context) error { _, err := m.EnsureApp(ctx, s, pw); return err }
			do := create
			if tc.change != "" {
				require.NoError(t, create(ctx))
				c := childRun{Spec: s, Change: tc.change, Login: s.Database + "_other", Password: "another-password-0123456789", Limit: 17}
				inApp := connectAs(t, "postgres", s.Database)
				switch tc.change {
				case stepReadonlyLogin:
					dropAfter(t, nil, []string{c.Login})
				case stepReadAccess:
					mustExec(t, inApp, "CREATE TABLE public.notes (id int)", "REVOKE ALL ON public.notes FROM "+s.Readonly)
				case "owner":
					mustExec(t, inApp, "CREATE ROLE "+c.Login)
					dropAfter(t, []string{s.Database}, []string{c.Login})
				case "password":
					c.Login = s.App
				}
				do = func(ctx context.Context) error { return changes[tc.change](ctx, m, c) }
			}
			always := meddle(t, m, tc.match, func(int) bool { return true })
			err := do(ctx)
			requireCode(t, core.CodeExec, err)
			require.ErrorContains(t, err, "division by zero")
			require.Equal(t, 2, always.tries)

			m.runner = always.Runner
			once := meddle(t, m, tc.match, func(try int) bool { return try == 1 })
			require.NoError(t, do(ctx))
			require.GreaterOrEqual(t, once.tries, 2)
		})
	}
}

// However often a command has to wait for an earlier run, it is not longer than
// the limit in all.
func TestLeftoverWait_IsOneForTheWholeCommand_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	busy := func() (end func()) {
		conn := connectAs(t, "postgres", "postgres")
		mustExec(t, conn, "SET application_name = "+core.QuoteLiteral(runSessionName(s.Database)))
		return func() { _ = conn.Close(context.Background()) }
	}
	m.leftoverWait = 5 * time.Second

	time.AfterFunc(time.Second, busy())
	ctx, err = m.Settle(ctx, s.Database)
	require.NoError(t, err)
	_, left := m.withLeftoverLimit(ctx)
	require.Less(t, *left, 4500*time.Millisecond, "the wait before the first look")
	before := *left

	r := meddle(t, m, "CONNECTION LIMIT", func(try int) bool {
		if try == 1 {
			time.AfterFunc(time.Second, busy())
		}
		return try == 1
	})
	changed, err := m.SetConnectionLimit(ctx, s.Database, 17)
	require.NoError(t, err)
	require.True(t, changed)
	require.Less(t, *left, before-500*time.Millisecond, "the wait after a failed step")
	m.runner = r.Runner

	var end func()
	r = meddle(t, m, "CREATE ON DATABASE", func(int) bool { end = busy(); return true })
	_, err = m.SetAppSchemas(ctx, s.Database, s.App, false)
	requireCode(t, codeInProgress, err)
	require.Equal(t, 1, r.tries)
	var e *core.Error
	require.ErrorAs(t, err, &e)
	require.Contains(t, e.Hint, "at most 35 seconds in all, 30 for its turn and 5 for this")
	require.ErrorContains(t, e.Unwrap(), "division by zero", "why it had to wait")
	require.LessOrEqual(t, *left, time.Duration(0))

	start := time.Now()
	_, err = m.SetConnectionLimit(ctx, s.Database, 18)
	requireCode(t, codeInProgress, err)
	require.Less(t, time.Since(start), 4*time.Second, "nothing is left to wait")
	end()
}

// The password given last is the only one that works, whatever an earlier run
// still does.
func TestSetLoginPassword_TheLastOneWins_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	const interrupted, last = "interrupted-password-0123", "last-password-0123456789"
	onlyTheLast := func(t *testing.T, s dbmodel.AppSpec, pw dbmodel.AppPasswords) {
		t.Helper()
		require.NoError(t, loginWorks(t, s.Database, s.App, last))
		require.Error(t, loginWorks(t, s.Database, s.App, interrupted))
		require.Error(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
	}
	set := func(t *testing.T, login, old, password string) []string {
		t.Helper()
		stmts, err := admin.SetRoleVerifier(login, old, mustVerifier(t, password))
		require.NoError(t, err)
		return stmts
	}
	t.Run("an earlier run comes too late", func(t *testing.T) {
		s, pw := testApp(t)
		_, err := m.EnsureApp(ctx, s, pw)
		require.NoError(t, err)
		late := set(t, s.App, verifierOf(t, super, s.App), interrupted)
		_, err = m.SetLoginPassword(ctx, s.App, last)
		require.NoError(t, err)
		_, err = m.runPsqlTx(ctx, defaultConnectDatabase, late)
		require.ErrorContains(t, err, "changed in the meantime")
		onlyTheLast(t, s, pw)
	})
	t.Run("an earlier run comes in between", func(t *testing.T) {
		s, pw := testApp(t)
		_, err := m.EnsureApp(ctx, s, pw)
		require.NoError(t, err)
		plain := m.runner
		r := meddle(t, m, "PASSWORD", func(try int) bool {
			if try == 1 {
				other := testManager(testSocket(t))
				other.runner = plain
				_, err := other.runPsqlTx(ctx, defaultConnectDatabase, set(t, s.App, verifierOf(t, super, s.App), interrupted))
				require.NoError(t, err)
			}
			return false
		})
		changed, err := m.SetLoginPassword(ctx, s.App, last)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, 2, r.tries)
		onlyTheLast(t, s, pw)
	})
	t.Run("the answer is lost after the change", func(t *testing.T) {
		s, pw := testApp(t)
		_, err := m.EnsureApp(ctx, s, pw)
		require.NoError(t, err)
		meddle(t, m, "PASSWORD", func(int) bool { return false }).lost = true
		changed, err := m.SetLoginPassword(ctx, s.App, last)
		require.NoError(t, err)
		require.True(t, changed, "this command made the change")
		changed, err = m.SetLoginPassword(ctx, s.App, last)
		require.NoError(t, err)
		require.False(t, changed)
		onlyTheLast(t, s, pw)
	})
}
