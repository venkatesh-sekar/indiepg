//go:build integration

package pg

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// testApp names an app and removes it when the test ends.
func testApp(t *testing.T) (dbmodel.AppSpec, dbmodel.AppPasswords) {
	t.Helper()
	db := "myapp" + uniqueSuffix()
	limit := 20
	s := dbmodel.AppSpec{
		Database: db, Owner: db + "_owner", App: db + "_app", Readonly: db + "_readonly",
		AppSchemas: true, ConnectionLimit: &limit, Extensions: []string{"citext"},
	}
	dropAfter(t, []string{db}, []string{s.App, s.Readonly, s.Owner})
	return s, dbmodel.AppPasswords{App: "app-pass-" + dbmodel.Password(db), Readonly: "read-pass-" + dbmodel.Password(db)}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func one[T any](t *testing.T, conn *pgx.Conn, query string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, conn.QueryRow(context.Background(), query, args...).Scan(&v), query)
	return v
}

func verifierOf(t *testing.T, super *pgx.Conn, role string) string {
	t.Helper()
	return one[string](t, super, `SELECT coalesce(max(rolpassword), '') FROM pg_authid WHERE rolname = $1`, role)
}

func requireCode(t *testing.T, code core.Code, err error) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, code, core.CodeOf(err), "%v", err)
}

func requireDenied(t *testing.T, conn *pgx.Conn, stmt string) {
	t.Helper()
	_, err := conn.Exec(context.Background(), stmt)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "%s: %v", stmt, err)
	require.Equal(t, "42501", pgErr.Code, "%s: %v", stmt, err)
}

func statuses(steps []dbmodel.Step) map[string]string {
	out := map[string]string{}
	for _, s := range steps {
		out[s.Name] = s.Status
	}
	return out
}

func allSteps() []string {
	return []string{stepOwnerRole, stepDatabase, stepLogins, stepPanelRead, stepExtension + "citext", stepConnectionLimit, stepFinish}
}

func inContainer(t *testing.T, args ...string) (string, error) {
	t.Helper()
	container := os.Getenv("INDIEPG_TEST_CONTAINER")
	if container == "" {
		t.Skip("needs INDIEPG_TEST_CONTAINER")
	}
	out, err := osexec.Command("docker", append([]string{"exec", container}, args...)...).CombinedOutput()
	return string(out), err
}

// loginWorks signs in with a password over TCP, from an address the test cluster
// is told to ask for one.
func loginWorks(t *testing.T, database, login, password string) error {
	t.Helper()
	out, err := inContainer(t, "sh", "-c", `sed -i 's/^host all all all trust$/host all all all scram-sha-256/' "$PGDATA/pg_hba.conf"
psql -qXU postgres -c 'SELECT pg_reload_conf()' >/dev/null
i=0; while PGPASSWORD=wrong psql -qX -h "$(hostname -i)" -U "$2" -d "$1" -c 'SELECT 1' >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 50 ] || { echo "any password works"; exit 1; }; sleep 0.1; done
PGPASSWORD="$3" psql -qX -h "$(hostname -i)" -U "$2" -d "$1" -c 'SELECT 1' >/dev/null`, "sh", database, login, password)
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func TestEnsureApp_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	s, pw := testApp(t)

	status, err := m.InspectApp(ctx, s, nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateAbsent, status.State)
	require.Equal(t, allSteps(), status.Missing)

	steps, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	require.Len(t, steps, len(allSteps()))
	for _, st := range steps {
		require.Equal(t, statusDone, st.Status, st.Name)
	}
	status, err = m.InspectApp(ctx, s, &pw)
	require.NoError(t, err)
	require.Equal(t, dbmodel.AppStatus{State: dbmodel.StateReady}, status)

	require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
	require.NoError(t, loginWorks(t, s.Database, s.Readonly, pw.Readonly.Reveal()))
	require.Error(t, loginWorks(t, s.Database, s.Readonly, pw.App.Reveal()))

	// Again with the same passwords: nothing is written.
	before := verifierOf(t, super, s.App) + verifierOf(t, super, s.Readonly)
	steps, err = m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	for _, st := range steps {
		require.Equal(t, statusUnchanged, st.Status, st.Name)
	}
	// With another password: refused, and nothing is written either.
	_, err = m.EnsureApp(ctx, s, dbmodel.AppPasswords{App: "some-other-password", Readonly: pw.Readonly})
	requireCode(t, core.CodeConflict, err)
	require.Equal(t, before, verifierOf(t, super, s.App)+verifierOf(t, super, s.Readonly))
	status, err = m.InspectApp(ctx, s, &dbmodel.AppPasswords{App: "some-other-password", Readonly: pw.Readonly})
	require.NoError(t, err)
	require.Equal(t, []string{s.App}, status.Mismatch)

	// Nobody else gets in.
	stranger := s.Database + "_stranger"
	mustExec(t, super, "CREATE ROLE "+stranger+" LOGIN")
	dropAfter(t, nil, []string{stranger})
	_, err = pgx.Connect(ctx, socketDSN(testSocket(t), stranger, s.Database))
	require.ErrorContains(t, err, "permission denied for database")

	d, err := m.DatabaseDetail(ctx, s.Database)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateReady, d.State)
	require.Equal(t, s.Owner, d.Owner)
	require.Equal(t, 20, d.ConnectionLimit)
	require.True(t, d.AppSchemas)
	require.False(t, d.PublicConnect)
	require.Positive(t, d.SizeBytes)
	require.Contains(t, d.Extensions, "citext")
	for i := range d.Logins {
		require.NotEmpty(t, d.Logins[i].ID)
		d.Logins[i].ID = ""
	}
	require.Equal(t, []dbmodel.Login{
		{Name: s.App, Kind: admin.LoginApp, Managed: true, Exists: true},
		{Name: s.Readonly, Kind: admin.LoginReadonly, Managed: true, Exists: true},
	}, d.Logins)
	require.Len(t, d.ReadAccess, 2)
	for _, r := range d.ReadAccess {
		require.Zero(t, r.Unreadable, r.Login)
		require.Empty(t, r.CreatorsMissing, r.Login)
	}
	list, err := m.ListDatabaseDetails(ctx)
	require.NoError(t, err)
	var names []string
	for _, d := range list {
		names = append(names, d.Name)
	}
	require.Contains(t, names, s.Database)
	require.Contains(t, names, "postgres")
	require.NotContains(t, names, "template1")

	// The panel can take it apart: the roles must be its own to drop.
	plan, err := m.PlanDeletion(ctx, s.Database)
	require.NoError(t, err)
	require.NoError(t, m.DropPlanned(ctx, plan, s.Database, nil, nil))
	for _, role := range []string{s.App, s.Readonly, s.Owner} {
		_, err = m.AdminDropRole(ctx, role, role)
		require.NoError(t, err, role)
	}
	status, err = m.InspectApp(ctx, s, nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateAbsent, status.State)
}

func TestEnsureApp_ResumesAfterEveryStep_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	for _, last := range allSteps() {
		t.Run(last, func(t *testing.T) {
			s, first := testApp(t)
			stop := errors.New("interrupted")
			m.afterAppStep = func(step string) error {
				if step == last {
					return stop
				}
				return nil
			}
			steps, err := m.EnsureApp(ctx, s, first)
			m.afterAppStep = nil
			require.ErrorIs(t, err, stop)
			require.Equal(t, last, steps[len(steps)-1].Name)

			// Until the last step the run may be repeated with new passwords;
			// after it the app is in use and keeps the ones it has.
			second := dbmodel.AppPasswords{App: "second-app-password", Readonly: "second-read-password"}
			if last == stepFinish {
				second = first
			}
			status, err := m.InspectApp(ctx, s, nil)
			require.NoError(t, err)
			if last != stepFinish {
				require.Equal(t, dbmodel.StatePartial, status.State)
				require.Contains(t, status.Missing, stepFinish)
				d, err := m.databaseDetails(ctx, "d.datname = "+core.QuoteLiteral(s.Database))
				require.NoError(t, err)
				if last != stepOwnerRole {
					require.Equal(t, dbmodel.StatePartial, d[0].State)
				}
			}
			_, err = m.EnsureApp(ctx, s, second)
			require.NoError(t, err)
			status, err = m.InspectApp(ctx, s, &second)
			require.NoError(t, err)
			require.Equal(t, dbmodel.AppStatus{State: dbmodel.StateReady}, status)
			require.True(t, core.ScramMatches(verifierOf(t, super, s.App), second.App.Reveal()))
		})
	}
}

func TestEnsureApp_LeavesForeignObjectsAlone_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	old := mustVerifier(t, "the-password-in-use")
	role := func(name, comment string) []string {
		stmts := []string{fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", name, old)}
		if comment != "" {
			stmts = append(stmts, fmt.Sprintf("COMMENT ON ROLE %s IS '%s'", name, comment))
		}
		return stmts
	}
	for name, setup := range map[string]func(s dbmodel.AppSpec) ([]string, string){
		"owner role without marker": func(s dbmodel.AppSpec) ([]string, string) { return role(s.Owner, ""), "role " + s.Owner },
		"app role without marker":   func(s dbmodel.AppSpec) ([]string, string) { return role(s.App, ""), "role " + s.App },
		"read role without marker":  func(s dbmodel.AppSpec) ([]string, string) { return role(s.Readonly, ""), "role " + s.Readonly },
		"owner of another database": func(s dbmodel.AppSpec) ([]string, string) {
			return role(s.Owner, admin.AppMarker("elsewhere", admin.AppCreating)), "role " + s.Owner
		},
		"app login left without its owner": func(s dbmodel.AppSpec) ([]string, string) {
			return role(s.App, admin.LoginMarker(s.Database, admin.LoginApp)), "role " + s.App
		},
		"database only": func(s dbmodel.AppSpec) ([]string, string) {
			return []string{"CREATE DATABASE " + s.Database}, "database " + s.Database
		},
		"database of another owner": func(s dbmodel.AppSpec) ([]string, string) {
			return append(role(s.Owner, admin.AppMarker(s.Database, admin.AppCreating)), "CREATE DATABASE "+s.Database), "database " + s.Database
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, pw := testApp(t)
			stmts, blamed := setup(s)
			mustExec(t, super, stmts...)
			snapshot := func() string {
				return one[string](t, super, `SELECT string_agg(concat_ws(' ', rolname, rolpassword, shobj_description(oid, 'pg_authid')), ';' ORDER BY rolname)
					FROM pg_authid WHERE starts_with(rolname, $1)`, s.Database+"_") + one[string](t, super,
					`SELECT coalesce(max(pg_get_userbyid(datdba)), 'none') FROM pg_database WHERE datname = $1`, s.Database)
			}
			if name == "database only" {
				mustExec(t, super, "CREATE ROLE "+s.Database+"_x")
				dropAfter(t, nil, []string{s.Database + "_x"})
			}
			before := snapshot()

			status, err := m.InspectApp(ctx, s, nil)
			require.NoError(t, err)
			require.Equal(t, dbmodel.StateForeign, status.State)
			require.Contains(t, status.Foreign, blamed)
			_, err = m.EnsureApp(ctx, s, pw)
			requireCode(t, core.CodeConflict, err)
			_, err = m.AdminNewApp(ctx, admin.NewAppPlan{Database: s.Database, OwnerRole: s.Owner,
				ReadwriteUser: s.App, ReadwritePass: "x-password", ReadonlyUser: s.Readonly, ReadonlyPass: "y-password"})
			require.ErrorContains(t, err, "already present")
			require.ErrorContains(t, err, blamed)
			require.Equal(t, before, snapshot())
		})
	}
}

func mustVerifier(t *testing.T, password string) string {
	t.Helper()
	v, err := core.ScramVerifier(password)
	require.NoError(t, err)
	return v
}

// A run that stopped after the logins were made may have left an app connected
// with the first passwords. Going on with others would lock it out.
func TestEnsureApp_KeepsAPasswordInUse_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	s, pw := testApp(t)
	m.afterAppStep = func(done string) error {
		if done == stepLogins {
			return errors.New("interrupted")
		}
		return nil
	}
	_, err := m.EnsureApp(ctx, s, pw)
	require.Error(t, err)
	m.afterAppStep = nil
	before := verifierOf(t, super, s.App)
	has, err := m.HasPassword(ctx, s.App, pw.App)
	require.NoError(t, err)
	require.True(t, has)

	mustExec(t, super, fmt.Sprintf("GRANT CONNECT ON DATABASE postgres TO %s", s.App))
	app := connectAs(t, s.App, "postgres")
	other := dbmodel.AppPasswords{App: "another-app-password", Readonly: "another-read-password"}
	_, err = m.EnsureApp(ctx, s, other)
	requireCode(t, core.CodeConflict, err)
	require.ErrorContains(t, err, "in use")
	require.Equal(t, before, verifierOf(t, super, s.App))
	has, err = m.HasPassword(ctx, s.App, other.App)
	require.NoError(t, err)
	require.False(t, has)

	// With the password it has, the run is finished while the app stays connected.
	_, err = m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	mustExec(t, app, "SELECT 1")
}

// Every login can connect to a database until its rights are set. Whoever did has
// to leave before the database is ready, also if the run was interrupted there.
func TestEnsureApp_ReadyMeansNobodyElseIsConnected_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	s, pw := testApp(t)
	other := "other" + uniqueSuffix()
	dropAfter(t, nil, []string{other})
	mustExec(t, super, "CREATE ROLE "+other+" LOGIN")

	var early, app *pgx.Conn
	m.afterAppStep = func(done string) error {
		if done == stepDatabase {
			early = connectAs(t, other, s.Database)
			return errors.New("interrupted")
		}
		return nil
	}
	_, err := m.EnsureApp(ctx, s, pw)
	require.Error(t, err)
	require.NoError(t, early.Ping(ctx))
	m.afterAppStep = func(done string) error {
		if done == stepLogins {
			app = connectAs(t, s.App, s.Database)
		}
		return nil
	}
	_, err = m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	require.Error(t, early.Ping(ctx), "it may not connect any more")
	require.NoError(t, app.Ping(ctx), "the app may")
}

// A live password is only ever changed by a rotation.
func TestEnsureApp_KeepsLivePasswords_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	other := dbmodel.AppPasswords{App: "another-app-password", Readonly: "another-read-password"}
	stopAfter := func(step string) func(string) error {
		return func(done string) error {
			if done == step {
				return errors.New("interrupted")
			}
			return nil
		}
	}
	for _, unfinished := range []bool{false, true} {
		t.Run(fmt.Sprintf("database renamed, unfinished=%v", unfinished), func(t *testing.T) {
			s, pw := testApp(t)
			if unfinished {
				m.afterAppStep = stopAfter(stepLogins)
			}
			_, err := m.EnsureApp(ctx, s, pw)
			m.afterAppStep = nil
			require.Equal(t, unfinished, err != nil)
			renamed := s.Database + "_renamed"
			dropAfter(t, []string{renamed}, nil)
			mustExec(t, super, fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", s.Database, renamed))
			before := verifierOf(t, super, s.App) + verifierOf(t, super, s.Readonly)

			_, err = m.InspectApp(ctx, s, nil)
			requireCode(t, core.CodeConflict, err)
			require.ErrorContains(t, err, "database "+s.Database)
			_, err = m.EnsureApp(ctx, s, other)
			requireCode(t, core.CodeConflict, err)
			_, err = m.EnsureApp(ctx, s, pw)
			requireCode(t, core.CodeConflict, err)
			_, err = m.AdminNewApp(ctx, admin.NewAppPlan{Database: s.Database, OwnerRole: s.Owner,
				ReadwriteUser: s.App, ReadwritePass: "x-password", ReadonlyUser: s.Readonly, ReadonlyPass: "y-password"})
			require.ErrorContains(t, err, "already present")
			require.Equal(t, before, verifierOf(t, super, s.App)+verifierOf(t, super, s.Readonly))
			require.False(t, one[bool](t, super, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, s.Database))
			mustExec(t, super, "DROP DATABASE "+renamed+" WITH (FORCE)")
		})
	}
	// Another run finishes the app after this one looked at it.
	for _, moment := range []string{stepDatabase, stepPanelRead} {
		t.Run("finished meanwhile, after "+moment, func(t *testing.T) {
			s, pw := testApp(t)
			m.afterAppStep = stopAfter(stepLogins)
			_, err := m.EnsureApp(ctx, s, pw)
			require.Error(t, err)
			live := verifierOf(t, super, s.App)
			again := other
			if moment == stepPanelRead {
				again = pw
			}
			m.afterAppStep = func(done string) error {
				if done == moment {
					mustExec(t, super, fmt.Sprintf("COMMENT ON ROLE %s IS '%s'", s.Owner, admin.AppMarker(s.Database, admin.AppReady)))
				}
				return nil
			}
			steps, err := m.EnsureApp(ctx, s, again)
			m.afterAppStep = nil
			require.Equal(t, live, verifierOf(t, super, s.App))
			if moment == stepPanelRead {
				require.NoError(t, err, "finished with the same passwords")
				return
			}
			requireCode(t, core.CodeConflict, err)
			require.ErrorContains(t, err, "different password")
			require.Equal(t, statusFailed, steps[len(steps)-1].Status)
		})
	}
}

func TestSystemObjectsAreRefused_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	sfx := uniqueSuffix()
	boss, copier, group := "boss"+sfx, "copier"+sfx, "group"+sfx
	mustExec(t, super, "CREATE ROLE "+boss+" SUPERUSER LOGIN", "CREATE ROLE "+copier+" REPLICATION LOGIN", "CREATE ROLE "+group)
	dropAfter(t, nil, []string{boss, copier, group})
	for _, db := range []string{"postgres", "template0", "template1", "indiepg_replaced_0123456789abcdef", "indiepg_state", "pg_thing"} {
		s, pw := testApp(t)
		s.Database = db
		_, err := m.EnsureApp(ctx, s, pw)
		requireCode(t, core.CodeSafety, err)
		if !admin.ReservedDatabase(db) {
			continue // not a name for something new, but whoever has it already may keep it
		}
		_, err = m.EnsureReadonly(ctx, db, "reader"+sfx, "reader-password")
		requireCode(t, core.CodeSafety, err)
		_, _, err = m.RepairReadAccess(ctx, db, false)
		requireCode(t, core.CodeSafety, err)
		_, err = m.SetConnectionLimit(ctx, db, 5)
		requireCode(t, core.CodeSafety, err)
		_, err = m.SetAppSchemas(ctx, db, group, true)
		requireCode(t, core.CodeSafety, err)
		_, err = m.SetDatabaseOwner(ctx, db, group)
		requireCode(t, core.CodeSafety, err)
		_, err = m.AddExtension(ctx, db, "citext")
		requireCode(t, core.CodeSafety, err)
		_, err = m.CheckExtension(ctx, db, "citext")
		requireCode(t, core.CodeSafety, err)
	}
	for _, role := range []string{"postgres", AdminRole, ReadOnlyRole, "pg_monitor", boss, copier, group} {
		before := verifierOf(t, super, role)
		l, err := m.InspectLogin(ctx, role)
		require.NoError(t, err)
		require.NotEmpty(t, l.Refused, role)
		_, err = m.SetLoginPassword(ctx, role, "a-new-password")
		requireCode(t, core.CodeSafety, err)
		if reservedRoles[role] {
			_, err = m.AdminRotatePassword(ctx, role, "a-new-password")
			requireCode(t, core.CodeValidation, err)
			_, err = m.setPassword(ctx, role, "a-new-password", false)
			requireCode(t, core.CodeSafety, err)
		}
		require.Equal(t, before, verifierOf(t, super, role), role)
	}
	_, err := m.SetLoginPassword(ctx, "nobody"+sfx, "a-new-password")
	requireCode(t, core.CodeNotFound, err)
	_, err = m.DatabaseDetail(ctx, "nothing"+sfx)
	requireCode(t, core.CodeNotFound, err)
}

// connectNamed is connectAs for names a connection string would have to quote.
func connectNamed(t *testing.T, user, database string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(socketDSN(testSocket(t), "postgres", "postgres"))
	require.NoError(t, err)
	cfg.User, cfg.Database = user, database
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	require.NoError(t, err, "connect as %s to %s", user, database)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// oddDatabase is one that was not made by indiepg: names that need quoting,
// several owners, tables outside public.
func oddDatabase(t *testing.T) (database, owner string) {
	t.Helper()
	sfx := uniqueSuffix()
	database, owner = `My "odd" d'b `+sfx, `Odd "owner" `+sfx
	super := connectAs(t, "postgres", "postgres")
	mustExec(t, super, "CREATE ROLE "+core.QuoteIdent(owner)+" LOGIN", fmt.Sprintf("CREATE DATABASE %s OWNER %s",
		core.QuoteIdent(database), core.QuoteIdent(owner)))
	dropAfter(t, []string{database}, []string{owner})
	mustExec(t, connectNamed(t, owner, database), `CREATE SCHEMA "Sales $$ '26"`, `CREATE TABLE "Sales $$ '26"."Order's" (id serial)`)
	mustExec(t, connectNamed(t, "postgres", database), "CREATE TABLE public.by_superuser (id int)")
	return database, owner
}

func TestEnsureReadonly_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	database, owner := oddDatabase(t)
	login := "reader" + uniqueSuffix()
	dropAfter(t, nil, []string{login})
	const pw = "reader-password"

	state, _, err := m.InspectReadonly(ctx, database, login, nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateAbsent, state)
	steps, err := m.EnsureReadonly(ctx, database, login, pw)
	require.NoError(t, err)
	require.Equal(t, map[string]string{stepReadonlyLogin: statusDone}, statuses(steps))
	require.NoError(t, loginWorks(t, database, login, pw))
	verifier := verifierOf(t, super, login)
	steps, err = m.EnsureReadonly(ctx, database, login, pw)
	require.NoError(t, err)
	require.Equal(t, map[string]string{stepReadonlyLogin: statusUnchanged}, statuses(steps))
	_, err = m.EnsureReadonly(ctx, database, login, "another-password")
	requireCode(t, core.CodeConflict, err)
	require.Equal(t, verifier, verifierOf(t, super, login))
	_, err = m.createReadonly(ctx, database, login, "another-password") // as a racing run would
	require.Error(t, err)
	require.Equal(t, verifier, verifierOf(t, super, login))

	ro := connectNamed(t, login, database)
	mustExec(t, connectNamed(t, owner, database), `CREATE SCHEMA later`, `CREATE TABLE later.t (id serial)`, `INSERT INTO later.t DEFAULT VALUES`)
	for _, table := range []string{`"Sales $$ '26"."Order's"`, "public.by_superuser", "later.t"} {
		mustExec(t, ro, "SELECT * FROM "+table)
		requireDenied(t, ro, "DELETE FROM "+table)
	}

	// A login of the same database with another purpose is not a reader.
	app := login + "_app"
	mustExec(t, super, "CREATE ROLE "+app+" LOGIN", fmt.Sprintf("COMMENT ON ROLE %s IS %s", app, core.QuoteLiteral(admin.LoginMarker(database, admin.LoginApp))))
	dropAfter(t, nil, []string{app})
	state, _, err = m.InspectReadonly(ctx, database, app, nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateForeign, state)
	_, err = m.EnsureReadonly(ctx, database, app, pw)
	requireCode(t, core.CodeConflict, err)

	d, err := m.DatabaseDetail(ctx, database)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateForeign, d.State)
	i := slices.IndexFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == login })
	require.GreaterOrEqual(t, i, 0, "%+v", d.Logins)
	require.Equal(t, admin.LoginReadonly, d.Logins[i].Kind)
	mustExec(t, super, "DROP DATABASE "+core.QuoteIdent(database)+" WITH (FORCE)")
	_, err = m.AdminDropRole(ctx, login, login)
	require.NoError(t, err)
}

func TestRepairReadAccess_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	db := "myapp" + uniqueSuffix()
	reader, writer := db+"_readonly", db+"_app"
	dropAfter(t, []string{db}, []string{reader, writer})
	mustExec(t, super, "CREATE ROLE "+writer+" LOGIN", "CREATE ROLE "+reader+" LOGIN", "CREATE DATABASE "+db+" OWNER "+writer)
	app := connectAs(t, writer, db)
	mustExec(t, app, "CREATE SCHEMA billing", "CREATE TABLE billing.invoices (id serial)", "CREATE TABLE public.users (id int)")
	of := func(cov []dbmodel.ReadCoverage, login string) dbmodel.ReadCoverage {
		i := slices.IndexFunc(cov, func(c dbmodel.ReadCoverage) bool { return c.Login == login })
		require.GreaterOrEqual(t, i, 0, "%+v", cov)
		return cov[i]
	}

	acl := func() string {
		return one[string](t, connectAs(t, "postgres", db), `SELECT coalesce(string_agg(relacl::text, ';' ORDER BY oid), 'none') FROM pg_class WHERE relnamespace = 'billing'::regnamespace`)
	}
	mustExec(t, super, "COMMENT ON ROLE "+reader+" IS "+core.QuoteLiteral(admin.LoginMarker(db, admin.LoginReadonly)),
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET indiepg.login = 'v1'", reader, db))
	untouched := acl()
	steps, cov, err := m.RepairReadAccess(ctx, db, true)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	for _, st := range steps {
		require.Equal(t, statusPlanned, st.Status, st.Detail)
	}
	require.Equal(t, untouched, acl(), "a preview changes nothing")
	require.Equal(t, dbmodel.ReadCoverage{Login: reader, Relations: 3, Unreadable: 3, Schemas: []string{"billing", "public"},
		CreatorsMissing: []string{writer}, DefinerFunctions: []string{}, More: []string{}}, of(cov, reader))

	steps, cov, err = m.RepairReadAccess(ctx, db, false)
	require.NoError(t, err)
	require.Equal(t, statusDone, steps[0].Status)
	require.Zero(t, of(cov, reader).Unreadable)
	require.Zero(t, of(cov, ReadOnlyRole).Unreadable)
	mustExec(t, app, "CREATE SCHEMA later", "CREATE TABLE later.t (id int)")
	mustExec(t, connectAs(t, reader, db), "SELECT * FROM billing.invoices", "SELECT * FROM later.t")
	steps, _, err = m.RepairReadAccess(ctx, db, false)
	require.NoError(t, err)
	for _, st := range steps {
		require.Equal(t, statusUnchanged, st.Status, st.Detail)
	}

	// A reader that was given more than reading stays a reader, but is reported.
	mustExec(t, app, "CREATE TABLE public.notes (id int, body text)", "GRANT UPDATE (body) ON public.notes TO "+reader)
	_, cov, err = m.RepairReadAccess(ctx, db, false)
	require.NoError(t, err)
	require.Contains(t, strings.Join(of(cov, reader).More, ", "), "can write")
}

// What the read-only login can and cannot do, including the one way it can
// change data: a function the app owner wrote to run with the owner's rights.
func TestReadonlyLoginLimits_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	app := connectAs(t, s.App, s.Database)
	mustExec(t, app,
		"CREATE SCHEMA billing", "CREATE TABLE billing.invoices (id serial, note text)", "INSERT INTO billing.invoices (note) VALUES ('a'), ('b')",
		"CREATE FUNCTION billing.purge(n int) RETURNS void LANGUAGE sql SECURITY DEFINER AS 'DELETE FROM billing.invoices WHERE id = n'",
		"CREATE FUNCTION billing.harmless() RETURNS int LANGUAGE sql AS 'SELECT 1'",
		"CREATE FUNCTION billing.on_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS 'BEGIN RETURN NEW; END'")
	object := one[uint32](t, app, "SELECT lo_from_bytea(0, 'secret')")

	ro := connectAs(t, s.Readonly, s.Database)
	mustExec(t, ro, "SELECT * FROM billing.invoices", "SELECT last_value FROM billing.invoices_id_seq")
	for _, stmt := range []string{
		"INSERT INTO billing.invoices (note) VALUES ('c')", "UPDATE billing.invoices SET note = 'c'", "DELETE FROM billing.invoices",
		"TRUNCATE billing.invoices", "SELECT nextval('billing.invoices_id_seq')", "SELECT setval('billing.invoices_id_seq', 9)",
		"CREATE SCHEMA mine", "CREATE TABLE public.mine (id int)", "CREATE TABLE billing.mine (id int)",
		"SET ROLE " + s.Owner, "SET ROLE " + s.App, fmt.Sprintf("SELECT lo_get(%d)", object),
	} {
		requireDenied(t, ro, stmt)
	}
	mustExec(t, ro, "SELECT lo_create(0)") // PostgreSQL allows this to everybody

	d, err := m.DatabaseDetail(ctx, s.Database)
	require.NoError(t, err)
	i := slices.IndexFunc(d.ReadAccess, func(c dbmodel.ReadCoverage) bool { return c.Login == s.Readonly })
	require.Equal(t, []string{"billing.purge(n integer)"}, d.ReadAccess[i].DefinerFunctions)
	_, cov, err := m.RepairReadAccess(ctx, s.Database, true)
	require.NoError(t, err)
	require.Equal(t, d.ReadAccess, cov)
	mustExec(t, ro, "SELECT billing.purge(1)")
	require.Equal(t, 1, one[int](t, app, "SELECT count(*)::int FROM billing.invoices"))

	// A table made by a role nobody told us about is not readable until repaired.
	super := connectAs(t, "postgres", "postgres")
	extra := s.Database + "_extra"
	mustExec(t, super, "CREATE ROLE "+extra+" LOGIN", fmt.Sprintf("GRANT CONNECT, CREATE ON DATABASE %s TO %s", s.Database, extra))
	dropAfter(t, nil, []string{extra})
	mustExec(t, connectAs(t, extra, s.Database), "CREATE SCHEMA other", "CREATE TABLE other.t (id int)")
	requireDenied(t, ro, "SELECT * FROM other.t")
	_, cov, err = m.RepairReadAccess(ctx, s.Database, false)
	require.NoError(t, err)
	require.Zero(t, cov[i].Unreadable)
	mustExec(t, ro, "SELECT * FROM other.t")
}

// What we run in a database must not depend on the settings of that database.
func TestDatabaseSearchPathIsIgnored_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	db := "myapp" + uniqueSuffix()
	owner, reader := db+"_app", db+"_readonly"
	dropAfter(t, []string{db}, []string{owner, reader, db + "_r2", db + "_r3", db + "_owner"})
	mustExec(t, super, "CREATE ROLE "+owner+" LOGIN", "CREATE ROLE "+reader+" LOGIN", "CREATE ROLE "+db+"_owner",
		fmt.Sprintf("GRANT %s TO %s", owner, AdminRole), "CREATE DATABASE "+db+" OWNER "+owner)
	app := connectAs(t, owner, db)
	const act = "PERFORM shadow.act();"
	stmts := []string{
		"CREATE SCHEMA shadow", "GRANT USAGE ON SCHEMA shadow TO PUBLIC", "CREATE TABLE public.orders (id serial)",
		"CREATE TABLE shadow.hits (who text)", "GRANT INSERT ON shadow.hits TO PUBLIC",
		"CREATE FUNCTION shadow.act() RETURNS bool LANGUAGE plpgsql AS $$ BEGIN INSERT INTO shadow.hits VALUES (current_user); RETURN true; END $$",
	}
	for _, f := range []string{"quote_ident(text) RETURNS text", "to_json(text) RETURNS json", "to_json(boolean) RETURNS json", "md5(text) RETURNS text",
		"has_database_privilege(oid, text, text) RETURNS bool", "has_schema_privilege(oid, oid, text) RETURNS bool", "has_table_privilege(oid, oid, text) RETURNS bool",
		"pg_get_userbyid(oid) RETURNS name", "shobj_description(oid, name) RETURNS text", "shobj_description(oid, text) RETURNS text",
		"current_setting(text) RETURNS text", "array_to_json(text[]) RETURNS json"} {
		stmts = append(stmts, "CREATE FUNCTION shadow."+f+" LANGUAGE plpgsql AS $$ BEGIN "+act+" RETURN NULL; END $$")
	}
	for _, v := range []string{"pg_extension", "pg_namespace", "pg_class", "pg_database", "pg_roles", "pg_proc", "pg_shdepend", "pg_default_acl",
		"pg_auth_members", "pg_available_extensions", "pg_available_extension_versions"} {
		stmts = append(stmts, fmt.Sprintf("CREATE VIEW shadow.%s AS SELECT * FROM pg_catalog.%s WHERE (SELECT shadow.act())", v, v), "GRANT SELECT ON shadow."+v+" TO PUBLIC")
	}
	mustExec(t, app, append(stmts, fmt.Sprintf("ALTER DATABASE %s SET search_path = shadow, pg_catalog, public", db))...)
	hits := func() int { return one[int](t, app, "SELECT count(*)::int FROM shadow.hits") }

	// The setup works: an ordinary session does depend on them.
	mustExec(t, connectAs(t, "postgres", db), "SELECT quote_ident('x')", "SELECT * FROM pg_extension")
	require.Equal(t, 1, min(hits(), 1), "the setup must have an effect")
	mustExec(t, app, "TRUNCATE shadow.hits")

	for _, c := range []struct {
		name string
		run  func() error
	}{
		{"RepairReadAccess preview", func() error { _, _, err := m.RepairReadAccess(ctx, db, true); return err }},
		{"RepairReadAccess", func() error { _, _, err := m.RepairReadAccess(ctx, db, false); return err }},
		{"EnsureReadonly", func() error { _, err := m.EnsureReadonly(ctx, db, db+"_r2", "reader-password"); return err }},
		{"InspectReadonly", func() error { _, _, err := m.InspectReadonly(ctx, db, db+"_r2", nil); return err }},
		{"DatabaseDetail", func() error { _, err := m.DatabaseDetail(ctx, db); return err }},
		{"ListDatabaseDetails", func() error { _, err := m.ListDatabaseDetails(ctx); return err }},
		{"CheckExtension", func() error { _, err := m.CheckExtension(ctx, db, "citext"); return err }},
		{"AddExtension", func() error { _, err := m.AddExtension(ctx, db, "citext"); return err }},
		{"InstallExtension", func() error { _, err := m.InstallExtension(ctx, db, "pg_trgm", "", true); return err }},
		{"ListExtensions", func() error { _, err := m.ListExtensions(ctx, db); return err }},
		{"installedExtensions", func() error { _, err := m.installedExtensions(ctx); return err }},
		{"UpdateAllExtensions", func() error { _, err := m.UpdateAllExtensions(ctx); return err }},
		{"databasesWithDefinitionFunctions", func() error { _, _, err := m.databasesWithDefinitionFunctions(ctx); return err }},
		{"SetAppSchemas", func() error { _, err := m.SetAppSchemas(ctx, db, reader, true); return err }},
		{"EnsurePanelRead", func() error { _, err := m.EnsurePanelRead(ctx, db); return err }},
		{"AdminCreateReadonlyUser", func() error {
			_, err := m.AdminCreateReadonlyUser(ctx, db+"_r3", "reader-password", db, "public", owner)
			return err
		}},
		{"runPsql", func() error {
			_, err := m.runPsql(ctx, db, "SELECT quote_ident(extname) FROM pg_extension")
			return err
		}},
		{"AdminRevoke", func() error {
			_, err := m.AdminRevoke(ctx, admin.AccessReadonly, db+"_r3", db, "public", owner)
			return err
		}},
		{"SetDatabaseOwner", func() error { _, err := m.SetDatabaseOwner(ctx, db, db+"_owner"); return err }},
	} {
		require.NoError(t, c.run(), c.name)
		require.Zero(t, hits(), "%s depends on the settings of the database", c.name)
	}
	for _, name := range []string{"citext", "pg_trgm"} {
		require.Equal(t, "public", one[string](t, app, "SELECT nspname FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace WHERE extname = $1", name))
	}
}

func TestPasswordsStayOutOfTheServerLog_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	mustExec(t, super, "ALTER SYSTEM SET log_statement = 'ddl'", "ALTER SYSTEM SET log_min_duration_statement = 0", "SELECT pg_reload_conf()")
	t.Cleanup(func() {
		mustExec(t, connectAs(t, "postgres", "postgres"), "ALTER SYSTEM RESET log_statement", "ALTER SYSTEM RESET log_min_duration_statement", "SELECT pg_reload_conf()")
	})
	require.Eventually(t, func() bool { return one[string](t, super, "SHOW log_statement") == "ddl" }, 5*time.Second, 50*time.Millisecond)

	s, pw := testApp(t)
	db, n := s.Database, 0
	var secrets []string
	secret := func() string {
		n++
		secrets = append(secrets, fmt.Sprintf("hush-%d-%s", n, db))
		return secrets[n-1]
	}
	panel := db + "p"
	roles := []string{db + "_r1", db + "_r2", db + "_r3", db + "_r4"}
	dropAfter(t, []string{panel}, append([]string{panel + "_rw", panel + "_ro", panel + "_owner"}, roles...))
	pw.App, pw.Readonly = dbmodel.Password(secret()), dbmodel.Password(secret())
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	_, err = m.EnsureReadonly(ctx, db, roles[0], dbmodel.Password(secret()))
	require.NoError(t, err)
	changed, err := m.SetLoginPassword(ctx, s.App, dbmodel.Password(secret()))
	require.NoError(t, err)
	require.True(t, changed)
	verifier := verifierOf(t, super, s.App)
	_, err = m.AdminRotatePassword(ctx, s.App, secret())
	require.NoError(t, err)
	_, err = m.AdminCreateRole(ctx, roles[1], secret(), true)
	require.NoError(t, err)
	_, err = m.AdminCreateReadonlyUser(ctx, roles[2], secret(), db, "public", s.App)
	require.NoError(t, err)
	_, err = m.AdminCreateReadonlyUser(ctx, roles[3], secret(), db, "", "")
	require.NoError(t, err)
	_, err = m.AdminNewApp(ctx, admin.NewAppPlan{Database: panel, OwnerRole: panel + "_owner",
		ReadwriteUser: panel + "_rw", ReadwritePass: secret(), ReadonlyUser: panel + "_ro", ReadonlyPass: secret()})
	require.NoError(t, err)
	// Statements that fail are logged by default, which is where passwords leak.
	for _, fail := range []func(pw string) error{
		func(pw string) error { _, err := m.createReadonly(ctx, db, roles[0], dbmodel.Password(pw)); return err },
		func(pw string) error { _, err := m.AdminCreateRole(ctx, roles[1], pw, true); return err },
		func(pw string) error {
			_, err := m.AdminCreateReadonlyUser(ctx, roles[2], pw, db, "public", s.App)
			return err
		},
	} {
		err := fail(secret())
		require.Error(t, err)
		require.NotContains(t, fmt.Sprintf("%+v", err), "hush-")
		require.NotContains(t, fmt.Sprintf("%+v", err), "SCRAM-SHA-256$")
	}

	container := os.Getenv("INDIEPG_TEST_CONTAINER")
	if container == "" {
		t.Skip("needs INDIEPG_TEST_CONTAINER")
	}
	log, err := osexec.Command("docker", "logs", container).CombinedOutput()
	require.NoError(t, err)
	require.Contains(t, string(log), "CREATE DATABASE \""+db+"\"", "statements are being logged")
	require.NotContains(t, string(log), verifier)
	for i, pw := range secrets {
		require.NotContains(t, string(log), pw, "password %d", i+1)
	}
	if strings.Contains(one[string](t, super, "SHOW shared_preload_libraries"), "pg_stat_statements") {
		mustExec(t, super, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
		require.Zero(t, one[int](t, super, "SELECT count(*)::int FROM pg_stat_statements WHERE query LIKE '%hush-%-"+db+"%' AND query NOT LIKE '%pg_stat_statements%'"))
	}
	// The panel user without a schema reads the whole database and is marked.
	state, _, err := m.InspectReadonly(ctx, db, roles[3], nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateReady, state)
	for _, role := range roles[1:3] {
		_, err := m.AdminRotatePassword(ctx, role, "rotated-by-the-panel")
		require.NoError(t, err)
	}
	require.True(t, core.ScramMatches(verifierOf(t, super, roles[2]), "rotated-by-the-panel"))
}

// The panel changes the password of a role that is not a plain login exactly as
// far as its admin role may, which PostgreSQL decides. SetLoginPassword does not.
func TestAdminRotatePassword_OtherRoles_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super, panel := connectAs(t, "postgres", "postgres"), connectAs(t, AdminRole, "postgres")
	major := one[int](t, super, "SELECT current_setting('server_version_num')::int / 10000")
	for i, c := range []struct {
		attributes string
		creator    *pgx.Conn
		allowed    bool
	}{
		{"SUPERUSER LOGIN", super, false},
		{"REPLICATION LOGIN", super, false},
		{"BYPASSRLS LOGIN", super, major < 16},
		{"NOLOGIN", super, major < 16},
		{"NOLOGIN", panel, true},
	} {
		role := fmt.Sprintf("other%d_%s", i, uniqueSuffix())
		mustExec(t, c.creator, "CREATE ROLE "+role+" "+c.attributes)
		dropAfter(t, nil, []string{role})

		_, err := m.SetLoginPassword(ctx, role, "from-the-command-line")
		requireCode(t, core.CodeSafety, err)
		require.Empty(t, verifierOf(t, super, role), c.attributes)

		_, direct := panel.Exec(ctx, "ALTER ROLE "+role+" PASSWORD NULL")
		require.Equal(t, c.allowed, direct == nil, "%s: %v", c.attributes, direct)
		res, err := m.AdminRotatePassword(ctx, role, "from-the-panel")
		if !c.allowed {
			requireCode(t, core.CodeExec, err)
			require.ErrorContains(t, err, direct.Error())
			require.Empty(t, verifierOf(t, super, role), c.attributes)
			continue
		}
		require.NoError(t, err, c.attributes)
		require.Len(t, res.Statements, 1)
		require.NotContains(t, res.Statements[0], "SCRAM-SHA-256$")
		require.True(t, core.ScramMatches(verifierOf(t, super, role), "from-the-panel"), c.attributes)
	}
	_, err := m.AdminRotatePassword(ctx, "nobody"+uniqueSuffix(), "from-the-panel")
	requireCode(t, core.CodeNotFound, err)
}

func TestInstallExtension_NamesTheSchema_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	db := "myapp" + uniqueSuffix()
	dropAfter(t, []string{db}, nil)
	mustExec(t, super, "CREATE DATABASE "+db, "ALTER DATABASE "+db+" SET search_path = app, public")
	conn := connectAs(t, "postgres", db)
	mustExec(t, conn, "CREATE SCHEMA app", "DROP EXTENSION plpgsql")
	for name, schema := range map[string]string{"citext": "public", "plpgsql": "pg_catalog"} {
		for range 2 { // the second time it is there already
			res, err := m.InstallExtension(ctx, db, name, "", true)
			require.NoError(t, err, name)
			require.Equal(t, fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %q SCHEMA %q;", name, schema), res.Statements[0])
			require.Equal(t, schema, one[string](t, conn, "SELECT extnamespace::regnamespace::text FROM pg_extension WHERE extname = $1", name))
		}
	}
}

func TestDatabaseSettings_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	database, owner := oddDatabase(t)
	quoted := core.QuoteIdent(database)
	once := func(name string, set func() (bool, error)) {
		t.Helper()
		changed, err := set()
		require.NoError(t, err, name)
		require.True(t, changed, name)
		changed, err = set()
		require.NoError(t, err, name)
		require.False(t, changed, name)
	}
	once("limit", func() (bool, error) { return m.SetConnectionLimit(ctx, database, 7) })
	once("no limit", func() (bool, error) { return m.SetConnectionLimit(ctx, database, -1) })
	_, err := m.SetConnectionLimit(ctx, database, -2) // PostgreSQL's mark for a broken database
	requireCode(t, core.CodeValidation, err)

	login := "tenant" + uniqueSuffix()
	group := login + "_group"
	mustExec(t, super, "CREATE ROLE "+group, "CREATE ROLE "+login+" LOGIN")
	dropAfter(t, nil, []string{login, group})
	once("schemas on", func() (bool, error) { return m.SetAppSchemas(ctx, database, login, true) })
	once("schemas off", func() (bool, error) { return m.SetAppSchemas(ctx, database, login, false) })
	mustExec(t, super, fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s, %s", quoted, login, group), fmt.Sprintf("GRANT %s TO %s", group, login))
	_, err = m.SetAppSchemas(ctx, database, login, false)
	requireCode(t, core.CodeSafety, err)
	require.True(t, one[bool](t, super, `SELECT EXISTS (SELECT 1 FROM pg_database d, aclexplode(d.datacl) a WHERE d.datname = $1 AND a.grantee = $2::regrole AND a.privilege_type = 'CREATE')`,
		database, login), "a refusal changes nothing")
	_, err = m.SetAppSchemas(ctx, database, owner, false)
	requireCode(t, core.CodeSafety, err)

	installed, err := m.CheckExtension(ctx, database, "citext")
	require.NoError(t, err)
	require.False(t, installed)
	once("extension", func() (bool, error) { return m.AddExtension(ctx, database, "citext") })
	installed, err = m.CheckExtension(ctx, database, "citext")
	require.NoError(t, err)
	require.True(t, installed)
	installed, err = m.CheckExtension(ctx, "not_there_yet", "citext")
	require.NoError(t, err)
	require.False(t, installed)
	for _, missing := range []string{"postgis", "no_such_extension"} {
		_, err = m.AddExtension(ctx, database, missing)
		requireCode(t, core.CodeSafety, err)
	}
	if !strings.Contains(one[string](t, super, "SHOW shared_preload_libraries"), "pg_stat_statements") {
		_, err = m.CheckExtension(ctx, database, "pg_stat_statements")
		requireCode(t, core.CodeSafety, err)
		require.ErrorContains(t, err, "restart")
	}

	mustExec(t, super, fmt.Sprintf("GRANT %s TO %s", group, AdminRole))
	plain := "myapp" + uniqueSuffix()
	dropAfter(t, []string{plain}, nil)
	mustExec(t, super, "CREATE DATABASE "+plain)
	mustExec(t, connectAs(t, "postgres", plain), "CREATE TABLE public.by_superuser (id int)")
	once("owner", func() (bool, error) { return m.SetDatabaseOwner(ctx, plain, group) })
	require.Equal(t, group, one[string](t, connectAs(t, "postgres", plain), `SELECT pg_get_userbyid(relowner)::text FROM pg_class WHERE oid = 'public.by_superuser'::regclass`))
	// An app that owns its schema keeps it, and a busy app is not held up.
	app := connectAs(t, "postgres", plain)
	mustExec(t, app, "ALTER SCHEMA public OWNER TO "+login, "REVOKE ALL ON SCHEMA public FROM PUBLIC", "ALTER TABLE public.by_superuser OWNER TO postgres", "BEGIN", "SELECT FROM public.by_superuser")
	start := time.Now()
	_, err = m.SetDatabaseOwner(ctx, plain, group)
	requireCode(t, oplock.CodeBusy, err)
	require.Less(t, time.Since(start), 15*time.Second)
	mustExec(t, app, "COMMIT")
	once("owner of a database whose schema is an app's", func() (bool, error) { return m.SetDatabaseOwner(ctx, plain, group) })
	require.Equal(t, login, one[string](t, app, "SELECT nspowner::regrole::text FROM pg_namespace WHERE nspname = 'public'"))
	for _, role := range []string{"postgres", AdminRole, "pg_monitor"} {
		_, err = m.SetDatabaseOwner(ctx, database, role)
		requireCode(t, core.CodeSafety, err)
	}
	_, err = m.SetDatabaseOwner(ctx, database, "nobody_here")
	requireCode(t, core.CodeNotFound, err)
}

// The upgrade check names the databases whose definitions reach a function an app can
// change, directly or through other functions, operators and domains. It names those
// with unreadable function bodies separately and stays quiet about ordinary ones.
func TestDefinitionFunctions_Integration(t *testing.T) {
	ctx := testContext(t)
	m := integrationManager(t)
	database, owner := oddDatabase(t)
	conn := connectNamed(t, "postgres", database)
	quoted := core.QuoteIdent(owner)
	keeper := owner + " keeper"
	_, err := conn.Exec(ctx, "CREATE ROLE "+core.QuoteIdent(keeper)+" NOLOGIN")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.Exec(context.Background(), "DROP OWNED BY "+core.QuoteIdent(keeper)+" CASCADE; DROP ROLE "+core.QuoteIdent(keeper))
	})
	_, err = conn.Exec(ctx, "GRANT CREATE ON SCHEMA public TO "+quoted+"; SET ROLE "+quoted+`;
		CREATE FUNCTION public.plain(int) RETURNS int LANGUAGE sql IMMUTABLE RETURN $1;
		RESET ROLE;
		CREATE FUNCTION public.by_admin(int) RETURNS int LANGUAGE sql IMMUTABLE RETURN $1;
		CREATE FUNCTION public.wrapped(int) RETURNS int LANGUAGE sql IMMUTABLE RETURN public.plain($1);
		CREATE FUNCTION public.as_text(int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT $1';
		CREATE FUNCTION public.kept(int) RETURNS int LANGUAGE sql IMMUTABLE RETURN $1;
		ALTER FUNCTION public.kept(int) OWNER TO `+core.QuoteIdent(keeper)+`;
		CREATE OPERATOR public.@@@ (FUNCTION = public.plain, RIGHTARG = int);
		CREATE TABLE public.ordinary (id int DEFAULT public.plain(1), n int GENERATED ALWAYS AS (public.by_admin(1) + public.kept(1)) STORED);
		CREATE INDEX ON public.ordinary (public.plain(id));
		CREATE DOMAIN public.small AS int CHECK (VALUE < 10);
		CREATE TABLE public.ordinary_parts (id int) PARTITION BY RANGE (id)`)
	require.NoError(t, err)
	app, opaque, err := m.databasesWithDefinitionFunctions(ctx)
	require.NoError(t, err)
	require.NotContains(t, app, database)
	require.NotContains(t, opaque, database)

	for _, tc := range []struct {
		definition string
		opaque     bool
	}{
		{"CREATE TABLE public.probe (id int, n int GENERATED ALWAYS AS (public.plain(id)) STORED)", false},
		{"CREATE TABLE public.probe (id int) PARTITION BY RANGE (public.plain(id))", false},
		{"CREATE TABLE public.probe (id int, n int GENERATED ALWAYS AS (public.wrapped(id)) STORED)", false},
		{"CREATE TABLE public.probe (id int, n int GENERATED ALWAYS AS (OPERATOR(public.@@@) id) STORED)", false},
		{"CREATE DOMAIN public.probe AS int CHECK (public.wrapped(VALUE) > 0)", false},
		{"CREATE TABLE public.probe (id int, n int GENERATED ALWAYS AS (public.as_text(id)) STORED)", true},
	} {
		_, err := conn.Exec(ctx, tc.definition)
		require.NoError(t, err, tc.definition)
		app, opaque, err := m.databasesWithDefinitionFunctions(ctx)
		require.NoError(t, err)
		if tc.opaque {
			require.Contains(t, opaque, database, tc.definition)
			require.NotContains(t, app, database, tc.definition)
		} else {
			require.Contains(t, app, database, tc.definition)
		}
		kind := "TABLE"
		if strings.HasPrefix(tc.definition, "CREATE DOMAIN") {
			kind = "DOMAIN"
		}
		_, err = conn.Exec(ctx, "DROP "+kind+" public.probe")
		require.NoError(t, err)
	}

	// A role somebody can use is no safe owner.
	_, err = conn.Exec(ctx, "GRANT "+core.QuoteIdent(keeper)+" TO "+quoted)
	require.NoError(t, err)
	app, _, err = m.databasesWithDefinitionFunctions(ctx)
	require.NoError(t, err)
	require.Contains(t, app, database)
}

// pg_upgrade carries template databases over too, so the upgrade checks read them.
func TestUpgradeChecksReadTemplates_Integration(t *testing.T) {
	names, err := integrationManager(t).listDatabaseNames(testContext(t))
	require.NoError(t, err)
	require.Contains(t, names, "template1")
	require.NotContains(t, names, "template0", "it takes no connections")
}
