//go:build integration

package migrate

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// lookingRunner looks at the server after each command of an import.
type lookingRunner struct {
	exec.Runner
	mu   sync.Mutex
	look func()
}

func (r *lookingRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := r.Runner.Run(ctx, spec)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.look()
	return res, err
}

type serverRole struct {
	Name        string
	OID         uint32
	Own, Bypass bool
}

func rolesOf(t *testing.T, conn *pgx.Conn) []serverRole {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT rolname::text, oid, `+admin.OwnRole("r.rolname", "r.oid")+`, rolbypassrls FROM pg_catalog.pg_roles r`)
	require.NoError(t, err)
	roles, err := pgx.CollectRows(rows, pgx.RowToStructByPos[serverRole])
	require.NoError(t, err)
	return roles
}

// At no moment of an import may the panel take a login of the import for an app's, or
// an app's login for one of the import's: it ends the sessions of the former and does
// not show them.
func TestOwnRoleKnowsTheLoginsOfAnImportIntegration(t *testing.T) {
	env := newLiveEnv(t)
	likeOurs := []string{"indiepg_restore_0123456789abcdef", "indiepg_restore_soon", "indiepg_restore_0123456789abcdef0", "indiepg_app"}
	imported := []string{"watched_app", "indiepg_watched"}
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"watched", "watched_here"}, append(imported, likeOurs...))
		t.Cleanup(func() { env.cleared(t, []string{"watched", "watched_here"}, append(imported, likeOurs...)) })
		execAll(t, src, `CREATE ROLE watched_app LOGIN PASSWORD 'apppw'`, `CREATE ROLE indiepg_watched LOGIN`, `CREATE DATABASE watched OWNER watched_app`)
		env.as(t, env.src, "watched_app", "watched",
			`CREATE TABLE public.entries (id int)`, `INSERT INTO public.entries VALUES (1)`,
			`ALTER TABLE public.entries ENABLE ROW LEVEL SECURITY`, `ALTER TABLE public.entries FORCE ROW LEVEL SECURITY`,
			`GRANT SELECT ON public.entries TO indiepg_watched`, `CREATE MATERIALIZED VIEW public.filled AS SELECT 1 AS one`)
		for _, role := range likeOurs {
			execAll(t, tgt, `CREATE ROLE `+role+` LOGIN`)
			if role != likeOurs[0] { // the comment alone says nothing either
				execAll(t, tgt, `COMMENT ON ROLE `+role+` IS `+core.QuoteLiteral(tempMark))
			}
		}

		before := rolesOf(t, tgt)
		wasOwn := map[uint32]bool{} // the logins of the panel, if another test made them here
		for _, r := range before {
			wasOwn[r.OID] = r.Own
			require.Equal(t, r.Name == "indiepg_admin" || r.Name == "indiepg_readonly", r.Own, "role %s", r.Name)
		}
		made := map[string]bool{}
		var counting, other int // logins that count rows, and those that restore or fill views
		look := &lookingRunner{Runner: exec.NewOSRunner(core.Discard(), false), look: func() {
			for _, r := range rolesOf(t, tgt) {
				ofImport := !slices.ContainsFunc(before, func(b serverRole) bool { return b.OID == r.OID }) && !slices.Contains(imported, r.Name)
				require.Equal(t, ofImport || wasOwn[r.OID], r.Own, "role %s", r.Name)
				if ofImport {
					require.True(t, admin.ReservedRole(r.Name), "role %s", r.Name)
					made[r.Name] = r.Bypass
				}
			}
		}}
		run := func(job Job) {
			o := NewOrchestrator(NewEngine(look, core.Discard()), nil, nil, t.TempDir(), core.Discard())
			o.SetPanelRoleHardener(func(context.Context, []string) error { return nil })
			o.SetTrustedSource(trusted)
			clear(made)
			err := o.Direct(context.Background(), job, &notesText{})
			require.NoError(t, err, errorStderr(err))
			for _, bypass := range made {
				if bypass {
					counting++
				} else {
					other++
				}
			}
			requireSame(t, before, rolesOf(t, tgt), imported)
		}
		job := Job{Mode: ModeSingleDB, Source: env.src, Target: env.tgt, TargetDatabase: "watched_here"}
		job.Source.Database = "watched"
		run(job)
		job = env.clusterJob(t, []string{"watched"})
		job.ExistingRoles = env.rolesHere(t, nil)
		run(job)
		t.Logf("trusted %v: %d logins that count, %d others", trusted, counting, other)
		require.True(t, counting > 1 && other > 0)
	}
}

// requireSame requires that the roles of before are all there, and no others but those
// in imported.
func requireSame(t *testing.T, before, after []serverRole, imported []string) {
	t.Helper()
	for _, r := range after {
		if !slices.Contains(imported, r.Name) {
			require.Contains(t, before, r)
		}
	}
	for _, r := range before {
		require.Contains(t, after, r)
	}
}

// A database that an interrupted deletion renamed waits for its name. An import into
// that name and the cleanup after one leave it alone, and what only looks like a
// scratch database too.
func TestImportLeavesASetAsideDatabaseAloneIntegration(t *testing.T) {
	env := newLiveEnv(t)
	const name, aside, lookalike = "wanted", "indiepg_deleting_0123456789abcdef", "indiepg_check_0123456789abcdef"
	src, tgt := env.cleared(t, []string{name, aside, lookalike}, nil)
	t.Cleanup(func() { env.cleared(t, []string{name, aside, lookalike}, nil) })
	execAll(t, src, `CREATE DATABASE `+name)
	env.as(t, env.src, "postgres", name, `CREATE TABLE public.kept AS SELECT 'source' AS what`)
	execAll(t, tgt, `CREATE DATABASE `+name, `CREATE DATABASE `+lookalike)
	env.as(t, env.tgt, "postgres", name, `CREATE TABLE public.kept AS SELECT 'here' AS what`)
	oid := scalar[uint32](t, tgt, `SELECT oid FROM pg_database WHERE datname = $1`, name)
	mark := scalar[string](t, tgt, `SELECT system_identifier || '/' || $1::oid || '/' || $2 FROM pg_control_system()`, oid, name)
	inTransaction := func(stmts []string, err error) {
		t.Helper()
		require.NoError(t, err)
		execAll(t, tgt, append(append([]string{"BEGIN"}, stmts...), "COMMIT")...)
	}
	inTransaction(admin.SetAside(name, name, oid, nil, aside, mark))
	requireAside := func() {
		t.Helper()
		require.Equal(t, aside, scalar[string](t, tgt, `SELECT datname::text FROM pg_database WHERE oid = $1`, oid))
		require.Equal(t, mark, scalar[string](t, tgt, `SELECT `+admin.AsideMark("$1::oid"), oid))
		require.True(t, scalar[bool](t, tgt, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, lookalike))
	}

	for _, overwrite := range []bool{false, true} { // a new database, then a replaced one
		_, err := env.single(t, name, name, false, overwrite)
		require.NoError(t, err, errorStderr(err))
		requireAside()
	}
	// An import that is refused changes nothing about it either.
	_, err := env.single(t, name, name, false, false)
	require.Error(t, err)
	eng := NewEngine(exec.NewOSRunner(core.Discard(), false), core.Discard())
	require.NoError(t, eng.CleanupRestores(context.Background(), env.tgt))
	requireAside()

	execAll(t, tgt, `DROP DATABASE `+name)
	inTransaction(admin.PutBack(aside, name, oid))
	got := env.connect(t, env.tgt, "postgres", env.pw, name)
	require.Equal(t, "here", scalar[string](t, got, `SELECT what FROM public.kept`))
	require.True(t, strings.HasPrefix(aside, "indiepg_") && admin.TemporaryDatabase(aside))
}
