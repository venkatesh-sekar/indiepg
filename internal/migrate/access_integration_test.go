//go:build integration

package migrate

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// afterRestore calls a function when pg_restore has filled a database, while the import
// still has to hand it over.
type afterRestore struct {
	exec.Runner
	do func()
}

func (r *afterRestore) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := r.Runner.Run(ctx, spec)
	if spec.Name == "pg_restore" && slices.Contains(spec.Args, "-d") && !slices.Contains(spec.Args, "--schema-only") {
		r.do()
	}
	return res, err
}

// PostgreSQL lets everyone call a new function. One that was closed on the source is
// closed here too, and at no moment open.
func TestImportKeepsFunctionsClosedIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"vault"}, []string{"vault_user"})
	dropAll(t, tgt, []string{"vault"}, []string{"vault_user", "vault_owner", "vault_stranger"})
	execAll(t, src, `CREATE DATABASE vault`, `CREATE ROLE vault_user`)
	execAll(t, env.connect(t, env.src, "postgres", env.pw, "vault"),
		`CREATE TABLE public.secrets AS SELECT 'x' AS secret`,
		`CREATE FUNCTION public.secrets_of(who text, VARIADIC n int[]) RETURNS SETOF text LANGUAGE sql SECURITY DEFINER AS 'SELECT secret FROM public.secrets'`,
		`CREATE PROCEDURE public.tidy() LANGUAGE sql SECURITY DEFINER AS 'DELETE FROM public.secrets'`,
		`CREATE FUNCTION public.hello() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`REVOKE ALL ON FUNCTION public.secrets_of(text, int[]) FROM PUBLIC`, `REVOKE ALL ON PROCEDURE public.tidy() FROM PUBLIC`,
		`GRANT EXECUTE ON FUNCTION public.secrets_of(text, int[]) TO vault_user`)
	open := func() []string {
		c := env.connect(t, env.tgt, "postgres", env.pw, "vault")
		defer c.Close(context.Background())
		return scalar[[]string](t, c, `SELECT coalesce(array_agg(p.proname::text ORDER BY p.proname), '{}') FROM pg_proc p, aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
			WHERE p.pronamespace = 'public'::regnamespace AND a.grantee = 0`)
	}
	run := func(t *testing.T, job Job, trusted bool) *notesText {
		log := core.Discard()
		var during []string
		o := NewOrchestrator(NewEngine(&afterRestore{exec.NewOSRunner(log, false), func() {
			if scalar[bool](t, tgt, `SELECT has_database_privilege('vault_stranger', 'vault', 'CONNECT')`) {
				during = open()
			}
		}}, log), nil, nil, t.TempDir(), log)
		o.SetPanelRoleHardener(func(context.Context, []string) error { return nil })
		o.SetTrustedSource(trusted)
		rec := &notesText{}
		err := o.Direct(context.Background(), job, rec)
		require.NoError(t, err, errorStderr(err))
		if job.Mode == ModeSingleDB || !trusted {
			require.Empty(t, during, "within reach during the import")
		}
		require.Equal(t, []string{"hello"}, open())
		require.True(t, scalar[bool](t, tgt, `SELECT has_database_privilege('vault_stranger', 'vault', 'CONNECT')`))
		return rec
	}
	job := Job{Mode: ModeSingleDB, Source: env.src, Target: env.tgt, TargetDatabase: "vault"}
	job.Source.Database = "vault"
	execAll(t, tgt, `CREATE ROLE vault_owner`, `CREATE ROLE vault_stranger`)
	for how, trusted := range map[string]bool{"restricted": false, "trusted": true} {
		t.Run("new, "+how, func(t *testing.T) {
			execAll(t, tgt, `DROP DATABASE IF EXISTS vault WITH (FORCE)`)
			require.Contains(t, run(t, job, trusted).notes, "2 function(s)")
		})
		t.Run("empty, "+how, func(t *testing.T) {
			execAll(t, tgt, `DROP DATABASE vault WITH (FORCE)`, `CREATE DATABASE vault OWNER vault_owner`)
			run(t, job, trusted)
		})
		t.Run("replaced, "+how, func(t *testing.T) {
			job := job
			job.Overwrite = true
			run(t, job, trusted)
		})
		t.Run("whole server, "+how, func(t *testing.T) {
			job := env.clusterJob(t, []string{"vault"})
			job.ExistingRoles = env.rolesHere(t, nil)
			run(t, job, trusted)
			require.True(t, scalar[bool](t, env.connect(t, env.tgt, "postgres", env.pw, "vault"),
				`SELECT has_function_privilege('vault_user', 'public.secrets_of(text, int[])', 'EXECUTE')`))
		})
	}
}

// Replacing a database keeps who may do what with an object of the same name. An object
// that is new, or of another kind, is only for the owner.
func TestReplacementKeepsRightsByNameIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"names_src"}, nil)
	dropAll(t, tgt, []string{"names"}, []string{"names_owner", "names_app", "names_reader", "names_admin"})
	execAll(t, src, `CREATE DATABASE names_src`)
	execAll(t, env.connect(t, env.src, "postgres", env.pw, "names_src"), `CREATE SCHEMA sales`,
		`CREATE TABLE sales.orders (id int)`, `CREATE TABLE sales.payroll (id int)`, `CREATE TABLE public.report (id int)`,
		`CREATE SEQUENCE sales.numbers`, `CREATE FUNCTION public.price(int) RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`CREATE FUNCTION public.price(text) RETURNS int LANGUAGE sql AS 'SELECT 1'`)
	execAll(t, tgt, `CREATE ROLE names_owner`, `CREATE ROLE names_app`, `CREATE ROLE names_reader`, `CREATE ROLE names_admin SUPERUSER`)
	for how, trusted := range map[string]bool{"restricted": false, "trusted": true} {
		t.Run(how, func(t *testing.T) {
			execAll(t, tgt, `DROP DATABASE IF EXISTS names WITH (FORCE)`, `CREATE DATABASE names OWNER names_owner`)
			execAll(t, env.connect(t, env.tgt, "postgres", env.pw, "names"),
				`CREATE SCHEMA sales AUTHORIZATION names_app`, `GRANT USAGE ON SCHEMA sales TO names_reader`,
				`CREATE TABLE sales.orders (id int)`, `ALTER TABLE sales.orders OWNER TO names_app`,
				`GRANT SELECT ON sales.orders TO names_reader WITH GRANT OPTION`, `GRANT ALL ON sales.orders TO names_admin`,
				`CREATE SEQUENCE sales.numbers`, `GRANT SELECT ON SEQUENCE sales.numbers TO names_reader`,
				`CREATE VIEW public.report AS SELECT 1 AS id`, `GRANT SELECT ON public.report TO names_reader`,
				`CREATE FUNCTION public.price(int) RETURNS int LANGUAGE sql AS 'SELECT 2'`,
				`REVOKE ALL ON FUNCTION public.price(int) FROM PUBLIC`, `GRANT EXECUTE ON FUNCTION public.price(int) TO names_reader`)
			rec, err := env.single(t, "names_src", "names", trusted, true)
			require.NoError(t, err, errorStderr(err))
			c := env.connect(t, env.tgt, "postgres", env.pw, "names")
			require.Equal(t, `names_app price(text) EXECUTE, names_app sales CREATE, names_app sales USAGE, names_app sales.orders DELETE, names_app sales.orders INSERT, `+
				`names_app sales.orders SELECT, names_app sales.orders UPDATE, names_reader price(integer) EXECUTE, names_reader price(text) EXECUTE, `+
				`names_reader sales USAGE, names_reader sales.numbers SELECT, names_reader sales.orders SELECT, names_reader sales.orders SELECT WITH GRANT OPTION`,
				scalar[string](t, c, `SELECT string_agg(r || ' ' || what, ', ' ORDER BY r COLLATE "C", what COLLATE "C") FROM unnest(ARRAY['names_app', 'names_reader']) r, LATERAL (
					SELECT o.oid::regclass || ' ' || p AS what FROM pg_class o, unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE', 'TRIGGER', 'REFERENCES', 'SELECT WITH GRANT OPTION']) p
						WHERE o.relkind = 'r' AND o.oid >= 16384 AND has_table_privilege(r, o.oid, p)
					UNION ALL SELECT o.oid::regclass || ' ' || p FROM pg_class o, unnest(ARRAY['SELECT', 'USAGE', 'UPDATE']) p WHERE o.relkind = 'S' AND has_sequence_privilege(r, o.oid, p)
					UNION ALL SELECT o.oid::regprocedure || ' EXECUTE' FROM pg_proc o WHERE proname = 'price' AND has_function_privilege(r, o.oid, 'EXECUTE')
					UNION ALL SELECT 'sales ' || p FROM unnest(ARRAY['USAGE', 'CREATE']) p WHERE has_schema_privilege(r, 'sales', p)) x`))
			require.False(t, scalar[bool](t, c, `SELECT EXISTS (SELECT 1 FROM pg_class c, aclexplode(relacl) a WHERE a.grantee = 'names_admin'::regrole)`))
			require.Contains(t, rec.notes, `Besides the owner "names_owner": "names_app" (reads and changes 1), "names_reader" (reads 1)`)
			require.NotContains(t, rec.notes, "names_admin")
		})
	}
}

// What the server's administrator put into a database without tables stays the administrator's.
func TestImportLeavesExistingObjectsAloneIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"plain_src"}, nil)
	dropAll(t, tgt, []string{"kept"}, []string{"kept_owner"})
	execAll(t, src, `CREATE DATABASE plain_src`)
	execAll(t, env.connect(t, env.src, "postgres", env.pw, "plain_src"), `CREATE TABLE public.items (id int)`)
	execAll(t, tgt, `CREATE ROLE kept_owner`, `CREATE DATABASE kept OWNER kept_owner`)
	c := env.connect(t, env.tgt, "postgres", env.pw, "kept")
	execAll(t, c, `CREATE SCHEMA ops`, `CREATE FUNCTION ops.restart() RETURNS int LANGUAGE sql SECURITY DEFINER AS 'SELECT 1'`, `REVOKE ALL ON FUNCTION ops.restart() FROM PUBLIC`)
	_, err := env.single(t, "plain_src", "kept", false, false)
	require.NoError(t, err, errorStderr(err))
	require.Equal(t, "ops postgres, ops.restart() postgres, items kept_owner", scalar[string](t, c, `SELECT concat('ops ', (SELECT nspowner::regrole FROM pg_namespace WHERE nspname = 'ops'),
		', ops.restart() ', (SELECT proowner::regrole FROM pg_proc WHERE proname = 'restart'), ', items ', (SELECT relowner::regrole FROM pg_class WHERE relname = 'items'))`))
	require.False(t, scalar[bool](t, c, `SELECT has_function_privilege('kept_owner', 'ops.restart()', 'EXECUTE')`))
}

// The login the panel made for the app of a database can use what is imported into it.
// The same login name with another database behind it can't.
func TestImportOpensToTheAppLoginIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"shop_src"}, nil)
	dropAll(t, tgt, []string{"shop"}, []string{"shop_owner", "shop_app", "shop_old", "shop_guest"})
	execAll(t, src, `CREATE DATABASE shop_src`)
	execAll(t, env.connect(t, env.src, "postgres", env.pw, "shop_src"), `CREATE TABLE public.items (id serial)`)
	bind, err := admin.BindLogin("shop", "shop_app")
	require.NoError(t, err)
	adopted, err := admin.MarkAdopted("shop", "shop_guest")
	require.NoError(t, err)
	execAll(t, tgt, `CREATE ROLE shop_owner`, `CREATE ROLE shop_app`, `CREATE ROLE shop_old`, `CREATE ROLE shop_guest`,
		`COMMENT ON ROLE shop_app IS `+core.QuoteLiteral(admin.LoginMarker("shop", admin.LoginApp)),
		`COMMENT ON ROLE shop_old IS `+core.QuoteLiteral(admin.LoginMarker("shop", admin.LoginApp)))
	for name, mode := range map[string][2]bool{"in place": {false, false}, "trusted": {true, false}, "replaced": {false, true}} {
		t.Run(name, func(t *testing.T) {
			execAll(t, tgt, `DROP DATABASE IF EXISTS shop WITH (FORCE)`, `CREATE DATABASE shop OWNER shop_owner`, bind, adopted)
			rec, err := env.single(t, "shop_src", "shop", mode[0], mode[1])
			require.NoError(t, err, errorStderr(err))
			c := env.connect(t, env.tgt, "postgres", env.pw, "shop")
			require.Equal(t, "true true false", scalar[string](t, c, `SELECT concat_ws(' ', has_table_privilege('shop_app', 'public.items', 'SELECT, INSERT')::text,
				has_sequence_privilege('shop_app', 'public.items_id_seq', 'USAGE')::text, has_table_privilege('shop_old', 'public.items', 'SELECT')::text)`))
			require.Contains(t, rec.notes, `"shop_app" (reads and changes 1)`)
			require.True(t, scalar[bool](t, c, `SELECT `+admin.Adopted(`'shop_guest'::regrole`, `(SELECT oid FROM pg_database WHERE datname = 'shop')`)),
				"deleting the database later must leave an adopted login, so the import keeps the mark")
		})
	}
}

// Whoever can become an administrator is one, as far as imported code is concerned.
func TestAdministratorsByMembershipIntegration(t *testing.T) {
	env := newLiveEnv(t)
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	roles := []string{"adm_plain", "adm_nested", "adm_dba", "adm_boss", "adm_maker", "adm_maker_member"}
	dropAll(t, tgt, nil, roles)
	execAll(t, tgt, `CREATE ROLE adm_boss SUPERUSER`, `CREATE ROLE adm_dba NOINHERIT IN ROLE adm_boss`, `CREATE ROLE adm_nested IN ROLE adm_dba`,
		`CREATE ROLE adm_maker CREATEROLE`, `CREATE ROLE adm_maker_member IN ROLE adm_maker`, `CREATE ROLE adm_plain`)
	log := core.Discard()
	got, err := NewEngine(exec.NewOSRunner(log, false), log).(*engine).privilegedRoles(context.Background(), env.tgt, "postgres")
	require.NoError(t, err)
	for _, r := range roles {
		require.Equal(t, r != "adm_plain", got[r], r)
	}
}

// A dump doesn't say here who owned a function on the source. Restored with superuser
// rights it belongs to a superuser at first, and must not stay that way: whoever calls
// it would act as one.
func TestTrustedRestoreLeavesNoCodeToASuperuserIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	dropAll(t, src, []string{"code_src"}, []string{"code_src_app"})
	dropAll(t, tgt, []string{"code"}, []string{"code_app", "code_admin"})
	execAll(t, src, `CREATE ROLE code_src_app`, `CREATE DATABASE code_src OWNER code_src_app`)
	c := env.connect(t, env.src, "postgres", env.pw, "code_src")
	execAll(t, c, `CREATE EXTENSION pg_trgm`,
		`CREATE FUNCTION public.whoami() RETURNS name LANGUAGE sql SECURITY DEFINER AS 'SELECT current_user'`,
		`CREATE TABLE public.items AS SELECT 1 AS id`, `CREATE VIEW public.seen AS SELECT id FROM public.items`,
		`CREATE FUNCTION public.on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN NULL; END'`,
		`CREATE EVENT TRIGGER watch ON ddl_command_end EXECUTE FUNCTION public.on_ddl()`,
		`ALTER FUNCTION public.whoami() OWNER TO code_src_app`, `ALTER TABLE public.items OWNER TO code_src_app`,
		`ALTER VIEW public.seen OWNER TO code_src_app`)
	execAll(t, tgt, `CREATE ROLE code_app`, `CREATE ROLE code_admin SUPERUSER`)
	for owner, want := range map[string]string{"": databaseOwnerRole, "code_app": "code_app", "code_admin": databaseOwnerRole} {
		t.Run("owner "+owner, func(t *testing.T) {
			execAll(t, tgt, `DROP DATABASE IF EXISTS code WITH (FORCE)`)
			if owner != "" {
				execAll(t, tgt, `CREATE DATABASE code OWNER `+owner)
			}
			notes, err := env.single(t, "code_src", "code", true, false)
			require.NoError(t, err, errorStderr(err))
			c := env.connect(t, env.tgt, "postgres", env.pw, "code")
			require.Equal(t, want+" "+want+" "+want, scalar[string](t, c, `SELECT concat_ws(' ', (SELECT proowner::regrole FROM pg_proc WHERE proname = 'whoami'),
				(SELECT relowner::regrole FROM pg_class WHERE relname = 'items'), (SELECT relowner::regrole FROM pg_class WHERE relname = 'seen'))`))
			require.Equal(t, want, scalar[string](t, c, `SELECT public.whoami()::text`))
			require.Equal(t, 1, scalar[int](t, c, `SELECT id FROM public.seen`))
			// Its body would run in every session that changes the schema, also in the panel's.
			// So it is switched off, and its function has no superuser as its owner either.
			require.Equal(t, want+" D", scalar[string](t, c, `SELECT concat_ws(' ', p.proowner::regrole, e.evtenabled) FROM pg_event_trigger e JOIN pg_proc p ON p.oid = e.evtfoid WHERE e.evtname = 'watch'`))
			require.Contains(t, notes.notes, "watch")
			require.Equal(t, "postgres", scalar[string](t, c, `SELECT DISTINCT proowner::regrole::text FROM pg_proc WHERE proname = 'similarity'`))
		})
	}
}
