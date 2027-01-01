//go:build integration

package migrate

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// dropAll removes databases and roles of a test from a server, before and after it.
func dropAll(t *testing.T, admin *pgx.Conn, dbs, roles []string) {
	t.Helper()
	drop := func() {
		for _, d := range dbs {
			_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+d+` WITH (FORCE)`)
		}
		for _, r := range roles {
			_, _ = admin.Exec(context.Background(), `DROP ROLE IF EXISTS `+r)
		}
	}
	drop()
	t.Cleanup(drop)
}

// maintenanceSource has two databases of the login maintenance: aaa_db with a function
// that runs with its rights, and zzz_db, whose restore fails.
func maintenanceSource(t *testing.T, env liveEnv) {
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"aaa_db", "zzz_db"}, []string{"visitor", "maintenance"})
	execAll(t, src, `CREATE ROLE maintenance LOGIN PASSWORD 'srcm'`, `CREATE ROLE visitor LOGIN PASSWORD 'visitorpw'`,
		`CREATE DATABASE aaa_db OWNER maintenance`, `CREATE DATABASE zzz_db OWNER maintenance`)
	a := env.connect(t, env.src, "maintenance", "srcm", "aaa_db")
	execAll(t, a, `CREATE TABLE public.x (id int)`, `INSERT INTO public.x VALUES (1)`,
		`CREATE FUNCTION public.who() RETURNS text LANGUAGE sql SECURITY DEFINER AS $$ SELECT current_user::text $$`)
	z := env.connect(t, env.src, "maintenance", "srcm", "zzz_db")
	execAll(t, z, `CREATE FUNCTION public.ok(int) RETURNS bool LANGUAGE sql IMMUTABLE AS 'select true'`,
		`CREATE TABLE public.y (id int CHECK (public.ok(id)))`, `INSERT INTO public.y VALUES (1)`,
		`CREATE OR REPLACE FUNCTION public.ok(int) RETURNS bool LANGUAGE sql IMMUTABLE AS 'select false'`)
	require.NoError(t, a.Close(context.Background()))
	require.NoError(t, z.Close(context.Background()))
}

// An imported object must never belong to a login of this server that may do more than
// its namesake on the source.
func TestImportNeverMeetsAnAdministratorOfTheSameNameIntegration(t *testing.T) {
	env := newLiveEnv(t)
	maintenanceSource(t, env)
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, tgt, []string{"aaa_db", "zzz_db"}, []string{"visitor", "maintenance"})
	execAll(t, tgt, `CREATE ROLE maintenance LOGIN SUPERUSER PASSWORD 'localm'`)
	before := serverState(t, tgt)

	_, err := env.cluster(t, []string{"aaa_db", "zzz_db"}, false)
	require.ErrorContains(t, err, `administrators of this server, nothing was changed: "maintenance"`)
	require.Equal(t, before, serverState(t, tgt), "refused before anything is written")
	require.True(t, scalar[bool](t, tgt, `SELECT rolsuper FROM pg_roles WHERE rolname = 'maintenance'`))
	_ = env.connect(t, env.tgt, "maintenance", "localm", "postgres")
}

// Rights that were set up on this server for something else don't open imported data.
func TestImportedTablesStayClosedIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"g_src"}, nil)
	dropAll(t, tgt, []string{"g_tgt"}, []string{"g_owner", "g_partner", "g_reader"})
	execAll(t, src, `CREATE DATABASE g_src`)
	s := env.connect(t, env.src, "postgres", env.pw, "g_src")
	execAll(t, s, `CREATE TABLE public.salaries (id int, amount int)`, `INSERT INTO public.salaries VALUES (1, 100)`)
	execAll(t, tgt, `CREATE ROLE g_owner LOGIN PASSWORD 'o'`, `CREATE ROLE g_partner LOGIN PASSWORD 'p'`, `CREATE ROLE g_reader LOGIN PASSWORD 'r'`)
	for name, overwrite := range map[string]bool{"into an empty database": false, "in place of one": true} {
		for how, trusted := range map[string]bool{"restricted": false, "trusted": true} {
			t.Run(name+" "+how, func(t *testing.T) {
				execAll(t, tgt, `DROP DATABASE IF EXISTS g_tgt WITH (FORCE)`, `CREATE DATABASE g_tgt OWNER g_owner`)
				o := env.connect(t, env.tgt, "g_owner", "o", "g_tgt")
				execAll(t, o, `GRANT CREATE, USAGE ON SCHEMA public TO g_partner`)
				p := env.connect(t, env.tgt, "g_partner", "p", "g_tgt")
				// The reader may read what the partner creates, nothing of the owner.
				execAll(t, p, `ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO g_reader`)
				if overwrite {
					execAll(t, o, `CREATE TABLE public.salaries (id int, amount int)`)
				}
				require.NoError(t, o.Close(ctx))
				require.NoError(t, p.Close(ctx))

				rec, err := env.single(t, "g_src", "g_tgt", trusted, overwrite)
				require.NoError(t, err)
				c := env.connect(t, env.tgt, "postgres", env.pw, "g_tgt")
				require.Equal(t, "g_owner", scalar[string](t, c, `SELECT relowner::regrole::text FROM pg_class WHERE oid = 'public.salaries'::regclass`))
				require.Empty(t, scalar[string](t, c, `SELECT coalesce(string_agg(r || ' ' || p, ', '), '')
					FROM unnest(ARRAY['g_partner', 'g_reader']) r, unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE']) p
					WHERE has_table_privilege(r, 'public.salaries', p)`))
				require.Contains(t, rec.notes, `Only "g_owner"`)
				require.Contains(t, rec.notes, `"g_partner"`, "says who may create tables but can't use these")
				require.NoError(t, c.Close(ctx))
			})
		}
	}
}

// rolesState is everything about the given roles, or about all but those.
func rolesState(t *testing.T, admin *pgx.Conn, except ...string) string {
	t.Helper()
	return scalar[string](t, admin, `SELECT string_agg(concat_ws('|', r.rolname, r.rolsuper, r.rolinherit, r.rolcreaterole, r.rolcreatedb, r.rolcanlogin,
		r.rolreplication, r.rolbypassrls, r.rolconnlimit, a.rolpassword, r.rolvaliduntil, r.rolconfig, shobj_description(r.oid, 'pg_authid'),
		(SELECT string_agg(m.roleid::regrole || ' ' || m.admin_option, ',' ORDER BY m.roleid::regrole::text) FROM pg_auth_members m WHERE m.member = r.oid),
		(SELECT string_agg(d.datname, ',' ORDER BY d.datname) FROM pg_database d WHERE d.datdba = r.oid)), E'\n' ORDER BY r.rolname)
		FROM pg_roles r JOIN pg_authid a ON a.oid = r.oid WHERE r.rolname <> ALL ($1)`, append([]string{}, except...))
}

// moverSource has two databases of the login mover. The login clerk may read them, and
// is a member of staff.
func moverSource(t *testing.T, env liveEnv) {
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"mover_a", "mover_b"}, []string{"clerk", "staff", "mover"})
	execAll(t, src, `CREATE ROLE mover LOGIN PASSWORD 'moverpw' VALID UNTIL '2090-01-01 05:30+05:30'`, `ALTER ROLE mover SET work_mem = '8MB'`,
		`COMMENT ON ROLE mover IS 'owns the shop'`, `CREATE ROLE staff NOLOGIN`, `CREATE ROLE clerk LOGIN PASSWORD 'clerkpw'`, `GRANT staff TO clerk`)
	for _, db := range []string{"mover_a", "mover_b"} {
		execAll(t, src, `CREATE DATABASE `+db+` OWNER mover`)
		c := env.connect(t, env.src, "mover", "moverpw", db)
		execAll(t, c, `CREATE TABLE public.x (id int)`, `INSERT INTO public.x VALUES (1)`, `GRANT SELECT ON public.x TO clerk`)
		require.NoError(t, c.Close(context.Background()))
	}
}

// A login that has another job on this server is only used when the operator says so,
// and stays what it was then too.
func TestImportLeavesExistingLoginsAloneIntegration(t *testing.T) {
	env := newLiveEnv(t)
	moverSource(t, env)
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dbs := []string{"mover_a", "mover_b"}
	dropAll(t, tgt, append([]string{"elsewhere"}, dbs...), []string{"clerk", "staff", "mover", "archive"})
	execAll(t, tgt, `CREATE ROLE mover LOGIN CREATEDB PASSWORD 'localpw'`, `CREATE DATABASE elsewhere OWNER mover`,
		`CREATE ROLE archive NOLOGIN`, `CREATE ROLE clerk LOGIN PASSWORD 'localclerk' CONNECTION LIMIT 3`, `GRANT archive TO clerk`,
		`ALTER ROLE clerk SET default_transaction_read_only = on`)
	state, roles := serverState(t, tgt), rolesState(t, tgt)

	_, err := env.cluster(t, dbs, false, "mover", "clerk")
	require.ErrorContains(t, err, `"mover" (another password; here CREATEDB LOGIN, on the source LOGIN VALID UNTIL`)
	require.ErrorContains(t, err, `owns here "elsewhere")`)
	require.ErrorContains(t, err, `here also a member of "archive"`)
	require.NotContains(t, err.Error(), "SCRAM")
	require.Equal(t, state, serverState(t, tgt))
	_, err = env.cluster(t, dbs, false, "clerk")
	require.ErrorContains(t, err, `1 role(s) of the source already exist`)
	require.Equal(t, state, serverState(t, tgt))
	require.Equal(t, roles, rolesState(t, tgt))

	rec, err := env.cluster(t, dbs, false)
	require.NoError(t, err)
	require.Contains(t, rec.notes, `were used as they are, as you chose: `)
	require.Contains(t, rec.notes, `GRANT "staff" TO "clerk"`)
	require.Equal(t, roles, strings.Replace(rolesState(t, tgt, "staff"), "|elsewhere,mover_a,mover_b", "|elsewhere", 1))
	require.False(t, scalar[bool](t, tgt, `SELECT pg_has_role('clerk', 'staff', 'MEMBER')`))
	c := env.connect(t, env.tgt, "clerk", "localclerk", "mover_a")
	require.Equal(t, 1, scalar[int](t, c, `SELECT id FROM public.x`))
}

// stepEngine stops an import once it has done a step: with an error, or until it's killed.
type stepEngine struct {
	PgEngine
	step string
	seen map[string]int
	stop func() error
}

func (e *stepEngine) after(step string, err error) error {
	e.seen[step]++
	if err == nil && e.step == step && e.seen[step] == 1 {
		return e.stop()
	}
	return err
}

func (e *stepEngine) RestoreGlobals(ctx context.Context, c ConnInfo, path string) error {
	if err := e.after("before the roles", nil); err != nil {
		return err
	}
	return e.after("roles", e.PgEngine.RestoreGlobals(ctx, c, path))
}

func (e *stepEngine) Restore(ctx context.Context, c ConnInfo, dump, db string, opts RestoreOpts) error {
	created := opts.OnCreated
	opts.OnCreated = func(ctx context.Context) error { return e.after("database", created(ctx)) }
	return e.after("restore", e.PgEngine.Restore(ctx, c, dump, db, opts))
}

func (e *stepEngine) CountTarget(ctx context.Context, c ConnInfo, db string) (map[TableKey]int64, error) {
	n, err := e.PgEngine.CountTarget(ctx, c, db)
	step := "verified " + db
	return n, e.after(step, err)
}

// An import that stops anywhere leaves the roles of this server as they were, and can be
// repeated: it knows the roles that it added itself.
func TestStoppedImportCanBeRepeatedIntegration(t *testing.T) {
	env := newLiveEnv(t)
	dbs := []string{"mover_a", "mover_b"}
	list, imports := os.Getenv("INDIEPG_TEST_MIGRATE_LIST"), int64(0)
	if list == "" {
		list = filepath.Join(t.TempDir(), "state.db")
	}
	run := func(step string, stop func() error) error {
		st, err := store.Open(list)
		require.NoError(t, err)
		defer st.Close()
		imports++
		o := env.orch(t)
		o.engine = &stepEngine{PgEngine: o.engine, step: step, seen: map[string]int{}, stop: stop}
		job := env.clusterJob(t, dbs)
		job.ExistingRoles = env.rolesHere(t, []string{"mover", "staff"})
		return o.Direct(context.Background(), job, &listRecorder{st: st, id: imports})
	}
	if step := os.Getenv("INDIEPG_TEST_MIGRATE_STOP"); step != "" {
		_ = run(step, func() error {
			require.NoError(t, os.WriteFile(os.Getenv("INDIEPG_TEST_MIGRATE_STOPPED"), nil, 0o600))
			select {}
		})
		t.Fatal("the import went past " + step)
	}
	moverSource(t, env)
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, tgt, dbs, []string{"clerk", "staff", "mover"})

	for _, step := range []string{"before the roles", "roles", "database", "restore", "verified mover_a", "verified mover_b"} {
		for _, how := range []string{"fails", "killed"} {
			t.Run(how+" at "+step, func(t *testing.T) {
				dropAll(t, tgt, dbs, []string{"clerk", "staff", "mover"})
				execAll(t, tgt, `CREATE ROLE clerk LOGIN PASSWORD 'localclerk'`)
				roles := rolesState(t, tgt)
				if how == "fails" {
					err := run(step, func() error { return core.ExecError("stopped here") })
					require.ErrorContains(t, err, "stopped here")
					if step == "before the roles" {
						require.ErrorContains(t, err, "no role was added or changed")
					} else {
						require.ErrorContains(t, err, `they stay for another try: "mover", "staff"`)
					}
				} else {
					stopped := filepath.Join(t.TempDir(), "stopped")
					child := osexec.Command(os.Args[0], "-test.run", "^TestStoppedImportCanBeRepeatedIntegration$")
					child.Env = append(os.Environ(), "INDIEPG_TEST_MIGRATE_STOP="+step, "INDIEPG_TEST_MIGRATE_STOPPED="+stopped, "INDIEPG_TEST_MIGRATE_LIST="+list)
					child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					require.NoError(t, child.Start())
					require.Eventually(t, func() bool { _, err := os.Stat(stopped); return err == nil }, 60*time.Second, 50*time.Millisecond)
					require.NoError(t, syscall.Kill(-child.Process.Pid, syscall.SIGKILL))
					_ = child.Wait()
				}
				require.Equal(t, roles, rolesStateBefore(t, tgt))

				require.NoError(t, run("", nil), "the same import again")
				requireNoLeftovers(t, tgt)
				require.Equal(t, roles, rolesStateBefore(t, tgt))
				require.Equal(t, "owns the shop", scalar[string](t, tgt, `SELECT shobj_description(oid, 'pg_authid') FROM pg_roles WHERE rolname = 'mover'`))
				require.True(t, scalar[bool](t, tgt, `SELECT shobj_description(oid, 'pg_authid') IS NULL FROM pg_roles WHERE rolname = 'staff'`))
				c := env.connect(t, env.tgt, "clerk", "localclerk", "mover_b")
				require.Equal(t, 1, scalar[int](t, c, `SELECT id FROM public.x`))
				require.NoError(t, c.Close(context.Background()))
				err := run("", nil)
				require.ErrorContains(t, err, `"mover" (same password and attributes; owns here "mover_a", "mover_b")`, "a finished import is not an unfinished one")
			})
		}
	}
}

// rolesStateBefore leaves out what the import adds, and the temporary role that a killed
// one leaves for the next to remove.
func rolesStateBefore(t *testing.T, admin *pgx.Conn) string {
	t.Helper()
	return rolesState(t, admin, append([]string{"mover", "staff"},
		scalar[[]string](t, admin, `SELECT coalesce(array_agg(rolname::text), '{}') FROM pg_roles WHERE rolname LIKE 'indiepg\_restore\_%'`)...)...)
}
