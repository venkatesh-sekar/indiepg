//go:build integration

// Live-Postgres test for owner-level access as the Manager applies it: the new
// owner gets the postgres-owned objects data imports leave behind (in every
// user schema, not just public), while objects owned by another role and
// extension members keep their owner. Run with `make test-integration`.
package pg

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

func TestAdminGrantOwner_HandsOverPostgresObjects_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	db, app, other := "go_owner_"+sfx, "go_owner_app_"+sfx, "go_owner_other_"+sfx
	dropAfter(t, []string{db}, []string{app, other})

	su := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, su,
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, app),
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, other),
		fmt.Sprintf(`CREATE DATABASE %q`, db), // owned by postgres, like an import target
	)
	// What a --no-owner restore into a postgres-owned database leaves behind,
	// plus an object another role owns and an extension's members.
	dbsu := connectAs(t, "postgres", db)
	mustExec(t, dbsu,
		`CREATE SCHEMA imported`,
		`CREATE TABLE imported.items(id serial PRIMARY KEY, name text)`,
		`INSERT INTO imported.items(name) VALUES ('a')`,
		`CREATE VIEW imported.item_names AS SELECT name FROM imported.items`,
		`CREATE FUNCTION imported.one() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`CREATE TYPE imported.mood AS ENUM ('ok')`,
		`CREATE TABLE public.notes(id int)`,
		`CREATE EXTENSION IF NOT EXISTS pg_trgm SCHEMA imported`,
		fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA imported TO %q`, other),
		fmt.Sprintf(`SET ROLE %q`, other),
		`CREATE TABLE imported.theirs(id int)`,
		`RESET ROLE`,
	)

	// Before the grant the app role cannot touch the imported table.
	appConn := connectAs(t, app, db)
	_, err := appConn.Exec(ctx, `ALTER TABLE imported.items ADD COLUMN before_grant int`)
	require.Error(t, err)

	res, err := m.AdminGrant(ctx, admin.AccessOwner, app, db, "public", "")
	require.NoError(t, err)
	require.True(t, res.OK)

	// A fresh session: the new owner can read and ALTER in the non-public schema.
	appConn = connectAs(t, app, db)
	mustExec(t, appConn,
		`ALTER TABLE imported.items ADD COLUMN added int`,
		`INSERT INTO imported.items(name, added) VALUES ('b', 1)`,
		`ALTER VIEW imported.item_names RENAME TO item_labels`,
		`ALTER TABLE public.notes ADD COLUMN body text`,
	)
	var n int
	require.NoError(t, appConn.QueryRow(ctx, `SELECT count(*) FROM imported.items`).Scan(&n))
	require.Equal(t, 2, n)

	owners := func(query string) map[string]string {
		rows, err := dbsu.Query(ctx, query)
		require.NoError(t, err)
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			require.NoError(t, rows.Scan(&k, &v))
			out[k] = v
		}
		require.NoError(t, rows.Err())
		return out
	}
	rels := owners(`SELECT c.relname, pg_get_userbyid(c.relowner) FROM pg_class c
	                 JOIN pg_namespace n ON n.oid = c.relnamespace
	                WHERE n.nspname IN ('imported', 'public') AND c.relkind IN ('r', 'v', 'S')`)
	require.Equal(t, app, rels["items"])
	require.Equal(t, app, rels["items_id_seq"], "the column's sequence follows its table")
	require.Equal(t, app, rels["item_labels"])
	require.Equal(t, app, rels["notes"])
	require.Equal(t, other, rels["theirs"], "objects owned by another role are never reassigned")

	misc := owners(`SELECT 'schema', pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'imported'
	          UNION ALL SELECT 'one', pg_get_userbyid(proowner) FROM pg_proc WHERE proname = 'one'
	          UNION ALL SELECT 'mood', pg_get_userbyid(typowner) FROM pg_type WHERE typname = 'mood'
	          UNION ALL SELECT 'trgm', pg_get_userbyid(proowner) FROM pg_proc WHERE proname = 'similarity'
	          UNION ALL SELECT 'db', pg_get_userbyid(datdba) FROM pg_database WHERE datname = current_database()`)
	require.Equal(t, app, misc["schema"])
	require.Equal(t, app, misc["one"])
	require.Equal(t, app, misc["mood"])
	require.Equal(t, app, misc["db"])
	require.Equal(t, "postgres", misc["trgm"], "extension members keep their owner")

	// And the owner still cannot alter the other role's table.
	_, err = appConn.Exec(ctx, `ALTER TABLE imported.theirs ADD COLUMN x int`)
	require.Error(t, err)

	// The panel can still browse the reassigned table.
	require.NoError(t, roCanRead(t, db, "imported.items"))
}
