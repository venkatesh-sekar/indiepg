package pg

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// deletionFacts is the row of deletionSQL.
type deletionFacts struct {
	System      string                     `json:"system"`
	OID         uint32                     `json:"oid"`   // 0: there is no such database
	Aside       bool                       `json:"aside"` // one that had this name is set aside
	Owner       string                     `json:"owner"`
	Ours        bool                       `json:"ours"` // what Postgres asks of a role that drops a database
	Connections []dbmodel.LoginConnections `json:"connections"`
	Roles       []struct {
		roleFacts
		Name    string   `json:"name"`
		Owner   bool     `json:"owner"`
		Gone    uint32   `json:"gone"`    // marked for a database of this name that is gone
		Adopted bool     `json:"adopted"` // made by someone else
		Reasons []string `json:"reasons"`
	} `json:"roles"`
}

// deletionSQL describes the database %[1]s and the roles that belong to it: its
// owner, the logins bound to it or named in its access list, and what an
// unfinished deletion left.
var deletionSQL = `WITH t AS (
  SELECT d.oid, d.datdba, coalesce(d.datacl, acldefault('d', d.datdba)) AS acl FROM pg_database d WHERE d.datname = %[1]s
), sys AS (SELECT system_identifier::text AS id FROM pg_control_system()
), candidate AS (
  SELECT r.oid, coalesce(r.oid = t.datdba, false) AS owns, NOT coalesce(r.oid = t.datdba
           OR (r.rolcanlogin AND EXISTS (SELECT 1 FROM aclexplode(t.acl) a WHERE a.grantee = r.oid AND a.privilege_type = 'CONNECT'))
           OR ` + admin.BoundDatabases("r.oid") + `::jsonb ? %[1]s, false) AS unlinked, t.oid AS now,
         CASE WHEN m.mark ~ '^[0-9]+/[0-9]+/' AND split_part(m.mark, '/', 1) = sys.id
               AND regexp_replace(m.mark, '^[0-9]+/[0-9]+/', '') = %[1]s THEN split_part(m.mark, '/', 2)::oid END AS marked
    FROM pg_roles r CROSS JOIN sys LEFT JOIN t ON true, LATERAL (SELECT ` + admin.RoleDeletionMark("r.oid") + ` AS mark) m
   WHERE NOT r.rolsuper AND NOT ` + admin.OwnRole("r.rolname", "r.oid") + ` AND left(r.rolname, 3) <> 'pg_'
), chosen AS (
  SELECT c.*, CASE WHEN c.unlinked AND NOT EXISTS (SELECT 1 FROM pg_database d WHERE d.oid = c.marked) THEN c.marked END AS gone FROM candidate c
)
SELECT json_build_object('system', (SELECT id FROM sys), 'oid', coalesce((SELECT oid::bigint FROM t), 0),
  'aside', EXISTS (SELECT 1 FROM pg_database d, sys WHERE d.datname ~ '` + admin.AsidePattern + `'
     AND ` + admin.AsideMark("d.oid") + ` = sys.id || '/' || d.oid || '/' || %[1]s),
  'owner', coalesce((SELECT pg_get_userbyid(datdba) FROM t), ''),
  'ours', coalesce((SELECT pg_has_role(%[2]s, datdba, 'USAGE') FROM t), false),
  'connections', (SELECT coalesce(json_agg(json_build_object('login', s.usename, 'count', s.n) ORDER BY s.usename), '[]') FROM (
     SELECT a.usename, count(*) AS n FROM pg_stat_activity a WHERE a.datid = (SELECT oid FROM t) AND ` + admin.ForeignSession + ` GROUP BY 1) s),
  'roles', (SELECT coalesce(json_agg(json_build_object('name', r.rolname, ` + roleFactsColumns + `,
       'owner', c.owns, 'gone', coalesce(c.gone::bigint, 0), 'adopted', ` + admin.Adopted("r.oid", "c.now") + `,
       'reasons', to_json(` + admin.ReasonsToKeep("r.oid", "coalesce(c.gone, c.now)") + `)) ORDER BY r.rolname), '[]')
     FROM chosen c JOIN pg_roles r ON r.oid = c.oid WHERE NOT c.unlinked OR c.gone IS NOT NULL))`

// PlanDeletion says what deleting a database would do: whose connections it ends,
// which roles go with it and which stay. It changes nothing. Reserved databases and
// those of roles that are not indiepg's are refused. A database that does not exist
// is no error: an earlier deletion may have left something. One that is still under
// way is waited for, because until it is over nobody can say what it leaves.
func (m *Manager) PlanDeletion(ctx context.Context, database string) (dbmodel.Deletion, error) {
	if err := core.ValidateIdentifier(database, "database"); err != nil {
		return dbmodel.Deletion{}, err
	}
	if reservedDatabases[database] {
		return dbmodel.Deletion{}, core.ValidationError("database %q is managed by indiepg and cannot be deleted", database)
	}
	// It may hold the only copy of what an interrupted import was to replace.
	if admin.ReservedDatabase(database) {
		return dbmodel.Deletion{}, core.ValidationError("database %q belongs to an import, which may still need it; it was not deleted", database).
			WithHint(admin.KeptForImport)
	}
	look := func() (f deletionFacts, err error) {
		err = m.queryJSON(ctx, defaultConnectDatabase, fmt.Sprintf(deletionSQL, core.QuoteLiteral(database), core.QuoteLiteral(AdminRole)), &f)
		return f, err
	}
	f, err := look()
	if err == nil && f.OID == 0 && f.Aside {
		if err = m.awaitLeftover(ctx, database); err == nil {
			f, err = look()
		}
	}
	if err != nil {
		return dbmodel.Deletion{}, err
	}
	if f.OID == 0 && f.Aside {
		return dbmodel.Deletion{}, &core.Error{Code: codeInProgress,
			Message: fmt.Sprintf("a deletion of database %q was interrupted and is not finished", database),
			Hint:    "look at it again in a minute; it has its name back then, or is gone"}
	}
	if f.OID != 0 && !f.Ours {
		return dbmodel.Deletion{}, core.ValidationError("database %q belongs to the role %q, which indiepg does not manage; it was not deleted", database, f.Owner).
			WithHint("if it should go, drop it as a Postgres superuser")
	}
	return f.plan(database), nil
}

func (f deletionFacts) plan(database string) dbmodel.Deletion {
	d := dbmodel.Deletion{Database: database, Exists: f.OID != 0, OID: f.OID, System: f.System,
		Connections: f.Connections, DeleteLogins: []string{}, KeepLogins: []dbmodel.KeptLogin{}}
	for _, r := range f.Roles {
		ofApp, _, isApp := admin.ParseAppMarker(r.Comment)
		ofLogin, kind, isLogin := admin.ParseLoginMarker(r.Comment)
		var proven bool
		switch {
		case r.Gone != 0:
			// Shown and confirmed before the database went.
			proven = isApp && ofApp == database || isLogin && ofLogin == database
		case r.Owner:
			proven = isApp && ofApp == database || r.madeFor(database, kind)
		default:
			proven = r.madeFor(database, kind)
		}
		switch {
		case !proven:
			d.KeepLogins = append(d.KeepLogins, dbmodel.KeptLogin{Name: r.Name, Reason: "was not made by indiepg for this database"})
		case r.Adopted:
			d.KeepLogins = append(d.KeepLogins, dbmodel.KeptLogin{Name: r.Name, Reason: "was made by someone else and only adopted for this database"})
		case len(r.Reasons) > 0:
			d.KeepLogins = append(d.KeepLogins, dbmodel.KeptLogin{Name: r.Name, Reason: strings.Join(r.Reasons, ", ")})
		default:
			d.DeleteLogins = append(d.DeleteLogins, r.Name)
			if r.Gone != 0 {
				d.Marked = append(d.Marked, r.Name)
			}
		}
	}
	return d
}

// DropPlanned drops the database of a plan. The sessions of the logins in end are
// ended; if any other login is connected, nothing happens. The roles in logins,
// which must come from the same plan, are marked first, so that they can still be
// told apart once the database is gone. The database is dropped under a name of its
// own (admin.SetAside), so it is the one that was planned, whatever is renamed
// meanwhile. If it cannot be dropped it gets its name back, here or, after a crash,
// from FinishDeletions.
func (m *Manager) DropPlanned(ctx context.Context, d dbmodel.Deletion, confirm string, end, logins []string) error {
	var random [8]byte
	_, _ = rand.Read(random[:]) // never fails
	aside, dbMark := admin.AsideName(random), admin.DeletionMark(d.System, d.OID, d.Database)
	move, err := admin.SetAside(d.Database, confirm, d.OID, end, aside, dbMark)
	if err != nil {
		return err
	}
	ctx = withSessionName(ctx, runSessionName(d.Database))
	var mark, unmark []string
	for _, login := range logins {
		if !slices.Contains(d.DeleteLogins, login) {
			return core.InternalError("pg: %q is not one of the logins to delete", login)
		}
		if slices.Contains(d.Marked, login) {
			continue
		}
		set, err := admin.SetDeletionMark(login, dbMark)
		if err != nil {
			return err
		}
		clear, err := admin.ClearDeletionMark(login)
		if err != nil {
			return err
		}
		mark, unmark = append(mark, set), append(unmark, clear)
	}
	if len(mark) > 0 {
		if _, err := m.runPsqlTx(ctx, defaultConnectDatabase, mark); err != nil {
			return err
		}
	}
	// One session, so that FinishDeletions sees it for as long as it may still drop.
	script := append([]string{asideLockTimeout, "BEGIN;", readWrite, pinSearchPathLocal}, move...)
	stop := m.endSessions(ctx, admin.EndSessions(d.OID, end, runSessionName(d.Database)))
	_, err = m.runPsqlScript(ctx, defaultConnectDatabase, append(script, "COMMIT;", admin.DropAside(aside)))
	stop()
	if err == nil {
		return nil
	}
	// Whoever asked may be gone by now, but the name must come back.
	ctx = context.WithoutCancel(ctx)
	now, lookErr := m.afterDrop(ctx, d)
	if lookErr != nil {
		return core.ExecError("it is not known whether database %q was deleted: %s", d.Database, firstLine(err.Error())).
			WithHint("look at it again; if it is missing, its name comes back within a minute after Postgres does").Wrap(errors.Join(err, lookErr))
	}
	why, refused := refusedBySQL(err)
	if now == "" && !refused {
		return nil
	}
	if len(unmark) > 0 && now != "" {
		// A mark means nothing while its database exists, so this is only tidiness.
		if _, clearErr := m.runPsqlTx(ctx, defaultConnectDatabase, unmark); clearErr != nil {
			m.log.Warn("could not take back the note on the logins of a database that was not deleted", "database", d.Database, "err", clearErr)
		}
	}
	const again = "nothing was deleted; look at it again"
	switch {
	case now == aside:
		return core.ConflictError("database %q was not deleted, and is called %q now: %s", d.Database, aside, firstLine(err.Error())).
			WithHint("it gets its name back as soon as no other database has it and nobody is connected to it").Wrap(err)
	case now != "" && now != d.Database:
		return core.ConflictError("database %q was not deleted: it is called %q now", d.Database, now).WithHint(again).Wrap(err)
	case refused:
		return core.ConflictError("database %q was not deleted: %s", d.Database, why).WithHint(again).Wrap(err)
	case strings.Contains(err.Error(), "is being accessed by other users"):
		return core.ConflictError("database %q was not deleted: it is in use", d.Database).WithHint(again).Wrap(err)
	}
	// Postgres names the database as it was called at that moment.
	return core.ExecError("database %q was not deleted: %s", d.Database, strings.ReplaceAll(firstLine(err.Error()), aside, d.Database)).WithHint(again).Wrap(err)
}

const (
	// asideLockTimeout bounds the wait for a lock on the database. Somebody else may
	// be renaming it, or copying it.
	asideLockTimeout = "SET lock_timeout = '10s';"
	// endSessionsEvery is much shorter than the 5 s for which Postgres waits for the
	// sessions of a database that is renamed.
	endSessionsEvery = 300 * time.Millisecond
)

// endSessions runs query again and again until stop is called.
func (m *Manager) endSessions(ctx context.Context, query string) (stop func()) {
	ctx, cancel := context.WithCancel(withSessionName(ctx, ""))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(endSessionsEvery):
			}
			if _, err := m.runPsql(ctx, defaultConnectDatabase, "SET search_path = pg_catalog; "+query); err != nil && ctx.Err() == nil {
				m.log.Warn("could not end the sessions of a database that is deleted", "err", err)
			}
		}
	}()
	return func() { cancel(); <-done }
}

// afterDrop returns what the database of a plan is called now, or "" if it is gone,
// after a try to drop it whose answer was an error: that try may be done, or still
// under way. A database that was only set aside has its name back then, if possible.
// It waits for a Postgres that is just starting again.
func (m *Manager) afterDrop(ctx context.Context, d dbmodel.Deletion) (name string, err error) {
	ctx, cancel := context.WithTimeout(ctx, m.leftoverWait)
	defer cancel()
	for {
		if err = m.awaitLeftover(ctx, d.Database); err == nil {
			if backErr := m.FinishDeletions(ctx, d.Database); backErr != nil {
				m.log.Warn("a database that was not deleted does not have its name back yet", "database", d.Database, "err", backErr)
			}
			err = m.queryJSON(ctx, defaultConnectDatabase, fmt.Sprintf(`SELECT coalesce((SELECT to_json(datname) FROM pg_database WHERE oid = %d), '""')`, d.OID), &name)
		}
		if err == nil || core.CodeOf(err) == codeInProgress {
			return name, err
		}
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(leftoverPoll):
		}
	}
}

// setAside is a database that a deletion renamed and did not drop, and that nothing
// is dropping any more.
type setAside struct {
	OID     uint32   `json:"oid"`
	Name    string   `json:"name"`
	Was     string   `json:"was"`
	Half    bool     `json:"half"` // Postgres had begun to drop it
	Running []string `json:"running"`
}

// The sessions are read after the snapshot for the databases was taken. A rename that
// it shows was made by a session that is still there, or that will not drop any more.
var setAsideSQL = `SELECT coalesce(json_agg(json_build_object('oid', d.oid::bigint, 'name', d.datname,
    'was', regexp_replace(m.mark, '^[0-9]+/[0-9]+/', ''), 'half', d.datconnlimit = ` + fmt.Sprint(invalidDatabase) + `,
    'running', (SELECT coalesce(json_agg(a.application_name), '[]') FROM pg_stat_activity a
       WHERE a.usename = 'postgres' AND starts_with(a.application_name, 'indiepg-run-')))), '[]')
  FROM pg_database d, LATERAL (SELECT ` + admin.AsideMark("d.oid") + ` AS mark) m, pg_control_system() s
 WHERE d.datname ~ '` + admin.AsidePattern + `' AND starts_with(m.mark, s.system_identifier || '/' || d.oid || '/')`

// HasDeletionToFinish reports whether FinishDeletions has something to do that it can
// do: a name to give back that is free, or a drop to finish. It uses the panel's own
// connection and is cheap.
func (m *Manager) HasDeletionToFinish(ctx context.Context) (found bool, err error) {
	pool := m.PrivPool()
	if pool == nil {
		return false, nil
	}
	err = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_database d
  WHERE d.datname OPERATOR(pg_catalog.~) '`+admin.AsidePattern+`' AND (d.datconnlimit = `+fmt.Sprint(invalidDatabase)+` OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_database o WHERE o.datname = pg_catalog.regexp_replace(`+admin.AsideMark("d.oid")+`, '^[0-9]+/[0-9]+/', ''))))`).Scan(&found)
	return found, err
}

// FinishDeletions deals with the databases that an interrupted deletion renamed and
// did not drop: they get their names back. One that Postgres had begun to drop cannot
// be used any more, and is dropped. With a name, it looks only for the database that
// had it. A deletion that is still under way is left alone.
func (m *Manager) FinishDeletions(ctx context.Context, only string) error {
	var found []setAside
	if err := m.queryJSON(ctx, defaultConnectDatabase, setAsideSQL, &found); err != nil {
		return err
	}
	var failed []error
	for _, a := range found {
		if only != "" && a.Was != only || slices.Contains(a.Running, runSessionName(a.Was)) {
			continue
		}
		ctx := withSessionName(ctx, runSessionName(a.Was))
		if a.Half {
			if _, err := m.runPsqlScript(ctx, defaultConnectDatabase, []string{asideLockTimeout, admin.DropAside(a.Name)}); err != nil {
				failed = append(failed, core.ExecError("database %q could not be deleted completely; it is called %q now", a.Was, a.Name).Wrap(err))
				continue
			}
			m.log.Warn("finished an interrupted deletion", "database", a.Was)
			continue
		}
		back, err := admin.PutBack(a.Name, a.Was, a.OID)
		if err == nil {
			_, err = m.runPsqlTx(ctx, defaultConnectDatabase, append([]string{asideLockTimeout}, back...))
		}
		if err != nil {
			failed = append(failed, core.ExecError("database %q was not deleted, and is called %q until it can have its name back", a.Was, a.Name).Wrap(err))
			continue
		}
		m.log.Warn("a database whose deletion was interrupted has its name back", "database", a.Was)
	}
	return errors.Join(failed...)
}

// DropLeftLogins removes, all or none, roles of a plan whose database is gone.
func (m *Manager) DropLeftLogins(ctx context.Context, database string, logins []string) error {
	var f deletionFacts
	if err := m.queryJSON(ctx, defaultConnectDatabase,
		fmt.Sprintf(deletionSQL, core.QuoteLiteral(database), core.QuoteLiteral(AdminRole)), &f); err != nil {
		return err
	}
	var stmts []string
	for _, r := range f.Roles {
		if r.Gone == 0 || !slices.Contains(logins, r.Name) {
			continue
		}
		drop, err := admin.DropMarkedRole(r.Name, admin.DeletionMark(f.System, r.Gone, database), r.Gone)
		if err != nil {
			return err
		}
		stmts = append(stmts, drop...)
	}
	if len(stmts) == 0 {
		return nil // an answer was lost, they are gone already
	}
	ctx = withSessionName(ctx, runSessionName(database))
	_, err := m.runPsqlTx(ctx, defaultConnectDatabase, stmts)
	if why, refused := refusedBySQL(err); refused {
		return core.ConflictError("%s", why).Wrap(err)
	}
	return err
}
