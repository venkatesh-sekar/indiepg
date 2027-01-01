//go:build integration

package migrate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// What the comparison with the source doesn't have in its database, or can't see. The
// note has to be true: each thing it names is checked on the imported database.
func TestImportNotesNameDifferencesIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src, tgt := env.cleared(t, []string{"plain_db", "odd_db", "odd_here"}, []string{"odd_owner", "odd_reader", "all_rights"})
	inTemplate := func(stmts ...string) { env.as(t, env.src, "postgres", "template1", stmts...) }
	inTemplate(`DROP TABLE IF EXISTS public.in_every_database`)
	execAll(t, src, `CREATE DATABASE plain_db`, `CREATE ROLE odd_owner LOGIN PASSWORD 'apppw'`, `CREATE DATABASE odd_db OWNER odd_owner`)
	env.as(t, env.src, "postgres", "plain_db", `CREATE EXTENSION hstore`, `CREATE TABLE public.t AS SELECT 1 AS id`)
	special := []string{"belong to postgres", "passed on rights", "did not carry over", "neither imported nor counted", "template1"}

	plain, err := env.cluster(t, []string{"plain_db"}, false)
	require.NoError(t, err, errorStderr(err))
	for _, s := range special {
		require.NotContains(t, plain.notes, s, "an ordinary database gets no such note")
	}

	env.as(t, env.src, "postgres", "plain_db", `CREATE ROLE all_rights`, `GRANT ALL ON public.t TO all_rights`)
	inTemplate(`CREATE TABLE public.in_every_database (id int)`)
	defer inTemplate(`DROP TABLE public.in_every_database`)
	rec, err := env.cluster(t, []string{"plain_db"}, false)
	require.NoError(t, err, errorStderr(err))
	require.Contains(t, rec.notes, "what template1 holds there: table public.in_every_database.")
	here := env.connect(t, env.tgt, "postgres", env.pw, "template1")
	require.False(t, scalar[bool](t, here, `SELECT to_regclass('public.in_every_database') IS NOT NULL`))
	here.Close(context.Background())

	// PostgreSQL 17 has the right to MAINTAIN. Nobody gets it who didn't have it. Two others are
	// left out on a superuser's table.
	require.Contains(t, rec.notes, "public.t (all_rights)")
	rights := `SELECT array_agg(a.privilege_type::text ORDER BY 1) FROM pg_class c, aclexplode(c.relacl) a
		WHERE c.oid = 'public.t'::regclass AND a.grantee = 'all_rights'::regrole AND a.privilege_type NOT IN ('REFERENCES', 'TRIGGER')`
	read := func(c ConnInfo) []string {
		conn := env.connect(t, c, "postgres", env.pw, "plain_db")
		defer conn.Close(context.Background())
		return scalar[[]string](t, conn, rights)
	}
	require.Equal(t, read(env.src), read(env.tgt))

	// Partitions on another server need a trusted import.
	env.as(t, env.src, "postgres", "odd_db", `CREATE EXTENSION postgres_fdw`, `CREATE SERVER far FOREIGN DATA WRAPPER postgres_fdw`,
		`CREATE TABLE public.orders (id int, place text) PARTITION BY LIST (place)`,
		`CREATE TABLE public.orders_here PARTITION OF public.orders FOR VALUES IN ('here')`,
		`CREATE FOREIGN TABLE public.orders_far PARTITION OF public.orders FOR VALUES IN ('far') SERVER far`,
		`INSERT INTO public.orders_here VALUES (1, 'here')`)
	execAll(t, tgt, `DROP ROLE IF EXISTS odd_owner`, `CREATE ROLE odd_owner LOGIN PASSWORD 'apppw'`, `CREATE ROLE odd_reader`, `CREATE DATABASE odd_here OWNER odd_owner`)
	env.as(t, env.tgt, "odd_owner", "odd_here", `CREATE SCHEMA sales`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA sales GRANT SELECT ON TABLES TO odd_reader`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO odd_reader`)
	rec, err = env.single(t, "odd_db", "odd_here", true, true)
	require.NoError(t, err, errorStderr(err))
	require.Contains(t, rec.notes, `neither imported nor counted: public.orders_far in "odd_here".`)
	require.Contains(t, rec.notes, `for these schemas did not carry over: sales in "odd_here".`)
	here = env.connect(t, env.tgt, "postgres", env.pw, "odd_here")
	require.Equal(t, []string{"public"}, scalar[[]string](t, here,
		`SELECT array_agg(DISTINCT n.nspname::text) FROM pg_default_acl d JOIN pg_namespace n ON n.oid = d.defaclnamespace WHERE d.defaclacl::text LIKE '%odd_reader%'`))
}
