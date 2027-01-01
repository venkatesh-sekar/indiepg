package pg

import (
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// provisionSQL builds the idempotent SQL run during Provision to create the two
// dedicated panel roles and enable pg_stat_statements.
//
// Read-only safety model (the core invariant from the design doc, §4.3/§7). The
// DB-level read-only boundary has two REQUIRED layers:
//
//  1. PRIVILEGE DENIAL. The read-only role is granted ONLY SELECT/USAGE/CONNECT
//     (per database, built by admin.PanelReadAccess and applied by every
//     database-creating path — panel create/new-app/schema, migration imports —
//     plus the serve-start and post-restore self-heal and the Data page repair);
//     it is never given a write privilege and is never made a member of a
//     writing role. A direct INSERT/UPDATE/DELETE/DDL is refused for want of
//     permission, whatever session GUC the role flips.
//  2. A READ ONLY TRANSACTION. Privilege denial does not cover code that runs
//     with someone else's privileges: USAGE on an app schema lets the role call
//     its functions (EXECUTE is PUBLIC by default), and a SECURITY DEFINER
//     function writes as its owner. Only a read-only transaction stops that, so
//     every read path runs the role's SQL inside one (beginReadTx: BEGIN READ
//     ONLY, always rolled back — a transaction cannot be switched back to
//     read-write once a query has run, not even by the function itself), and
//     the role's pools additionally pin default_transaction_read_only on every
//     connection (poolConfig). The ALTER ROLE ... SET below makes the same
//     default stick for any other session of the role. None of these is
//     optional: a read path that ran the role's SQL outside a READ ONLY
//     transaction would let it write through any such function.
//
// Hardening runs ONLY against the panel-managed `postgres` database (the DB
// Provision dials). On PostgreSQL <= 14 the public schema grants CREATE to the
// PUBLIC pseudo-role by default, and that grant is inherited by every role —
// a per-role REVOKE cannot strip it. So we REVOKE CREATE ON SCHEMA public FROM
// PUBLIC and re-GRANT it to the admin role, leaving the read-only role with no
// way to create (and thus own/write) scratch objects even if it flips its GUC
// off. This is safe precisely because it is scoped to `postgres`: that public
// schema is panel-managed, not an operator application schema. We never run it
// against the operator's user databases (where it would break their apps), so a
// read-only browse of an app DB can in principle still create scratch objects in
// that app's public schema — an accepted, app-DB-only limitation that never
// touches operator *data* (writes to existing tables remain privilege-denied).
//
// The admin role is a privileged login used solely for guided actions.
//
// Every identifier is validated then quoted; nothing is interpolated raw.
func provisionSQL() ([]string, error) {
	if err := core.ValidateIdentifier(ReadOnlyRole, "role"); err != nil {
		return nil, err
	}
	if err := core.ValidateIdentifier(AdminRole, "role"); err != nil {
		return nil, err
	}

	roQ := core.QuoteIdent(ReadOnlyRole)
	adQ := core.QuoteIdent(AdminRole)

	stmts := []string{
		// Read-only login role. Created idempotently via a DO block so re-running
		// Provision is safe. It logs in but is intentionally given no write
		// privileges; the per-database SELECT/USAGE grants that make a database
		// browseable are applied separately (admin.PanelReadAccess) when that
		// database is created, imported, or repaired — creating this role grants
		// it nothing on its own. Marking it explicitly NOSUPERUSER/NOCREATEDB/
		// NOCREATEROLE makes the read-only intent unmistakable even if the role
		// pre-existed.
		// NOINHERIT plus never granting it membership in a writing role keeps it
		// from acquiring write privileges; the read-only transaction (see the doc
		// comment) covers code that runs with another role's privileges.
		fmt.Sprintf(
			`DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN
    CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
  ELSE
    ALTER ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
  END IF;
END $$;`,
			core.QuoteLiteral(ReadOnlyRole), roQ, roQ,
		),
		// Privileged admin login role for guided actions. NOSUPERUSER on purpose:
		// the panel never connects as a Postgres superuser; it is granted the
		// specific creation privileges it needs.
		fmt.Sprintf(
			`DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN
    CREATE ROLE %s LOGIN NOSUPERUSER CREATEDB CREATEROLE;
  ELSE
    ALTER ROLE %s LOGIN NOSUPERUSER CREATEDB CREATEROLE;
  END IF;
END $$;`,
			core.QuoteLiteral(AdminRole), adQ, adQ,
		),
		// Default the read-only role's sessions to read-only transactions. This is
		// a USERSET GUC the role can flip in its own session, so on its own it is
		// not a boundary; the panel's read paths therefore also open every
		// transaction READ ONLY explicitly (beginReadTx) and re-pin this default on
		// each pooled connection. Together with privilege denial that is what keeps
		// a SECURITY DEFINER function in an app schema from writing through the
		// role (see the doc comment).
		fmt.Sprintf(`ALTER ROLE %s SET default_transaction_read_only = on;`, roQ),
		// HARDENING (authoritative boundary): strip the latent CREATE capability the
		// read-only role inherits via the PUBLIC pseudo-role, so that even if the GUC
		// above is flipped off the role still cannot create (and thus own/write)
		// objects. On PostgreSQL <= 14 the public schema grants CREATE to PUBLIC by
		// default; that is inherited by every role, so a per-role REVOKE is a no-op
		// against it. We must revoke from PUBLIC — and then re-GRANT to the admin
		// role so guided actions can still create objects. USAGE is untouched, so the
		// read-only role keeps the SELECT path. Both statements are idempotent and run
		// only against the panel-managed `postgres` database (see the doc comment).
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC;`,
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %s;`, adQ),
		// Belt-and-suspenders: also revoke any CREATE granted directly to the
		// read-only role. A no-op given the role is never granted CREATE, but it
		// documents the invariant and is idempotent.
		fmt.Sprintf(`REVOKE CREATE ON SCHEMA public FROM %s;`, roQ),
		// Ensure the read-only role is never a member of a writing role. Membership
		// in a privileged role would let it inherit (or SET ROLE to) write
		// capability and defeat the privilege-denial boundary. Revoking admin-role
		// membership is idempotent (a no-op when no membership exists) and documents
		// the invariant in the provisioning SQL itself.
		fmt.Sprintf(`REVOKE %s FROM %s;`, adQ, roQ),
		// Slow-query visibility. The schema is named because these statements run
		// with search_path pinned to pg_catalog, where nothing can be created.
		`CREATE EXTENSION IF NOT EXISTS pg_stat_statements SCHEMA public;`,
	}
	return stmts, nil
}

// adoptMigratedRolesSQL builds the statement that gives the panel admin role
// the same hold on roles a cluster migration created (replayed as postgres) that
// it has on roles the panel creates itself. On PostgreSQL 16+ a CREATEROLE role
// may only manage (ALTER/DROP, grant membership in) roles it holds ADMIN OPTION
// on, and CREATE ROLE by the panel admin implicitly grants the new role to its
// creator WITH ADMIN OPTION, INHERIT FALSE, SET FALSE. The source's copy of that
// grant is always stripped by the migration's globals filter, so it is
// re-granted here. Before 16, CREATEROLE alone manages every non-superuser role
// and the panel's own role creation grants no membership, so nothing is needed
// and "" is returned.
//
// Superusers and the protected roles are never granted: the superuser test runs
// server-side (a psql \gexec over pg_roles), and role names only ever travel as
// escaped string literals, with each GRANT's identifiers quoted by format(%I).
func adoptMigratedRolesSQL(roles []string, major int) (string, error) {
	if major < 16 {
		return "", nil
	}
	var lits []string
	for _, r := range roles {
		if r == "postgres" || r == AdminRole || r == ReadOnlyRole {
			continue
		}
		if err := core.ValidateCatalogName(r, "role"); err != nil {
			return "", err
		}
		lits = append(lits, core.QuoteLiteral(r))
	}
	if len(lits) == 0 {
		return "", nil
	}
	return fmt.Sprintf(
		`SELECT format('GRANT %%I TO %%I WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;', rolname, %s) FROM pg_roles WHERE NOT rolsuper AND rolname = ANY (ARRAY[%s]::text[]) \gexec`,
		core.QuoteLiteral(AdminRole), strings.Join(lits, ", "),
	), nil
}
