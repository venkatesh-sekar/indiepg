//go:build integration

package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// These tests stop an import with errors and let other people act in between. They use
// the panel only through its API. See import_kill_integration_test.go.

func kindOf(name string) killKind {
	for _, k := range killKinds {
		if k.name == name {
			return k
		}
	}
	panic(name)
}

// fresh is a running panel with both servers in the state that a kind of import starts from.
func (e killEnv) fresh(t *testing.T, kind string) (*panel, string) {
	t.Helper()
	e.reset(t, kindOf(kind))
	dir := t.TempDir()
	p := startPanel(t, dir)
	require.NoError(t, p.pg.HardenPanelRoles(context.Background(), nil))
	return p, dir
}

// restores matches the command that fills the database db.
func restores(text, db string) bool {
	return strings.HasPrefix(text, "pg_restore ") && (strings.Contains(text, "-d "+db+" ") || strings.Contains(text, "dbname='"+db+"'"))
}

// stopAt makes the first command that fits fail, and with down every later one as well,
// like a PostgreSQL that went away.
func (p *panel) stopAt(fits func(string) bool, down bool) {
	stopped, failed := false, false
	p.steps.before = func(text string) error {
		p.steps.mu.Lock()
		defer p.steps.mu.Unlock()
		if stopped = fits(text) && !failed || stopped && down; stopped {
			failed = true
			return core.ExecError("stopped here")
		}
		return nil
	}
}

func (p *panel) goOn() { p.steps.before, p.steps.after = nil, nil }

const rolesNow = `SELECT string_agg(concat_ws(' ', rolname, rolsuper, rolcreatedb, rolcanlogin, rolconnlimit,
	(SELECT string_agg(m.member::regrole || ':' || m.admin_option, ',' ORDER BY m.member::regrole::text) FROM pg_auth_members m WHERE m.roleid = r.oid)), E'\n' ORDER BY rolname)
	FROM pg_roles r WHERE rolname ~ '^kill_' OR rolname = 'other'`

// The panel itself changes the roles an import adds: it gives its administrator the hold
// on them. That is not a change by somebody else, but everything else is.
func TestRepeatedServerImportKnowsItsRolesIntegration(t *testing.T) {
	e := newKillEnv(t)
	kind := kindOf("server")
	for name, change := range map[string]string{
		"nobody changed them": "",
		"one is done":         "",
		"another right":       `ALTER ROLE kill_reader CREATEDB`,
		"another password":    `ALTER ROLE kill_reader PASSWORD 'changed'`,
		"another member":      `GRANT kill_owner TO other`,
		"another role":        `DROP ROLE kill_reader; CREATE ROLE kill_reader LOGIN`,
		"in use":              `CREATE DATABASE elsewhere OWNER kill_reader`,
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := e.fresh(t, "server")
			defer p.st.Close()
			sqlAll(t, e.tgt, `CREATE ROLE other LOGIN`)
			at, body := "kill_a", kind.body(e)
			if name == "one is done" {
				at = "kill_b"
			}
			p.stopAt(func(text string) bool { return restores(text, at) }, false)
			m := p.run(t, kind.path, body)
			require.Equal(t, "failed", m.Status)
			require.Contains(t, m.Error, "stopped here")
			p.goOn()
			require.True(t, one[bool](t, e.tgt, `SELECT count(*) = 3 FROM pg_roles WHERE rolname ~ '^kill_'`), "the roles stay for the repeat")
			for _, sql := range strings.Split(change, "; ") {
				if sql != "" {
					sqlAll(t, e.tgt, sql)
				}
			}
			roles := one[string](t, e.tgt, rolesNow)
			if at == "kill_b" {
				m = p.run(t, kind.path, body)
				require.Equal(t, "failed", m.Status, "logins can use kill_a since then")
				require.Contains(t, m.Error, `"kill_a"`)
				require.NotContains(t, m.Error, "kill_owner")
				body["exclude"] = []string{"kill_a"}
			}
			m = p.run(t, kind.path, body)
			if change == "" {
				require.Equal(t, "completed", m.Status, m.Error)
				sqlAll(t, e.tgt, `DROP ROLE other`)
				e.requireImported(t, kind, p)
				return
			}
			require.Equal(t, "failed", m.Status, "it took over a role that somebody else changed")
			require.Regexp(t, `"kill_(reader|owner)"`, m.Error)
			require.Equal(t, roles, one[string](t, e.tgt, rolesNow))
		})
	}
}

// The code of an event trigger runs as the superuser that changes the schema next, and a
// SECURITY DEFINER function as its owner. After a trusted import neither may lead an
// ordinary login to superuser rights, whatever that login does to its own functions.
func TestTrustedImportMakesNoSuperuserIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, kind := range []string{"trusted", "trusted empty", "trusted replace"} {
		t.Run(kind, func(t *testing.T) {
			p, _ := e.fresh(t, kind)
			defer p.st.Close()
			sqlAll(t, e.src, `DROP DATABASE IF EXISTS watched`, `CREATE DATABASE watched OWNER kill_owner`)
			d := e.srcDB(t, "watched")
			sqlAll(t, d, `CREATE TABLE public.items (id int)`, `ALTER TABLE public.items OWNER TO kill_owner`,
				`CREATE FUNCTION public.note() RETURNS void LANGUAGE sql AS 'SELECT 1'`, `ALTER FUNCTION public.note() OWNER TO kill_owner`,
				`CREATE FUNCTION public.on_ddl() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER AS 'BEGIN PERFORM public.note(); END'`,
				`CREATE FUNCTION public.report() RETURNS void LANGUAGE plpgsql SECURITY DEFINER AS 'BEGIN PERFORM public.note(); END'`,
				`CREATE EVENT TRIGGER watch ON ddl_command_end EXECUTE FUNCTION public.on_ddl()`)
			require.NoError(t, d.Close(context.Background()))
			body := kindOf(kind).body(e)
			body["source"].(map[string]any)["database"] = "watched"
			m := p.run(t, "/migrate/single-db", body)
			require.Equal(t, "completed", m.Status, m.Error)

			c := tgtDB(t, "postgres", "kill_a")
			owner := one[string](t, c, `SELECT proowner::regrole::text FROM pg_proc WHERE proname = 'note'`)
			require.False(t, one[bool](t, c, `SELECT rolsuper FROM pg_roles WHERE rolname = $1`, owner))
			// What the owner of the database could try.
			sqlAll(t, c, "SET SESSION AUTHORIZATION "+core.QuoteIdent(owner),
				fmt.Sprintf(`CREATE OR REPLACE FUNCTION public.note() RETURNS void LANGUAGE plpgsql AS $f$ BEGIN
					IF (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN ALTER ROLE %s SUPERUSER; END IF; END $f$`, core.QuoteIdent(owner)),
				`SELECT public.report()`, `CREATE TABLE public.more (id int)`, `RESET SESSION AUTHORIZATION`, `CREATE TABLE public.by_admin (id int)`)
			require.False(t, one[bool](t, c, `SELECT rolsuper FROM pg_roles WHERE rolname = $1`, owner), "%s is a superuser now", owner)
			require.Empty(t, one[string](t, c, `SELECT coalesce(string_agg(p.proname, ' '), '') FROM pg_proc p JOIN pg_roles r ON r.oid = p.proowner
				WHERE r.rolsuper AND p.pronamespace = 'public'::regnamespace`), "functions of a superuser")
			require.Contains(t, strings.Join(m.Notes, "\n"), "watch")
		})
	}
	sqlAll(t, e.src, `DROP DATABASE IF EXISTS watched`)
}

// PostgreSQL goes away in the middle of a Replace and is still away when the panel starts
// again. What the panel does about that import later must not touch a newer one.
func TestOldReplaceLeavesANewerImportAloneIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"replace", "trusted replace"} {
		t.Run(name, func(t *testing.T) {
			kind := kindOf(name)
			p, dir := e.fresh(t, name)
			p.stopAt(func(text string) bool { return restores(text, "kill_a") }, true)
			m := p.run(t, kind.path, kind.body(e))
			require.Equal(t, "failed", m.Status)
			require.NoError(t, p.st.Close())
			p = startAgain(t, dir, true)
			p.goOn()

			body := kind.body(e)
			for tries := 0; ; tries++ {
				body["overwrite"] = tries > 0
				if m = p.run(t, kind.path, body); m.Status == "completed" || tries == 1 {
					break
				}
				t.Logf("refused: %s", m.Error)
				require.Contains(t, m.Error, migrate.ReplacedName("kill_a"))
				require.Equal(t, 42, dataHere(t, migrate.ReplacedName("kill_a")), "the original is safe")
				settle(t, p.Server)
				require.Equal(t, 42, dataHere(t, "kill_a"), "the original is back")
			}
			require.Equal(t, "completed", m.Status, m.Error)
			app := tgtDB(t, "kill_app", "kill_a")
			sqlAll(t, app, `INSERT INTO public.items (id) VALUES (999999)`)
			require.NoError(t, app.Close(context.Background()))
			require.NoError(t, p.st.Close())
			p = startAgain(t, dir, false)
			defer p.st.Close()
			require.Equal(t, 20001, dataHere(t, "kill_a"), "the old import undid the newer one")
		})
	}
}

// Somebody else puts a database in the place of the import's own, right before that fails.
func TestRollbackRemovesOnlyItsOwnDatabaseIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"single", "replace", "trusted", "trusted replace"} {
		t.Run(name, func(t *testing.T) {
			kind := kindOf(name)
			p, dir := e.fresh(t, name)
			p.stopAt(func(text string) bool {
				if !restores(text, "kill_a") {
					return false
				}
				sqlAll(t, e.tgt, `DROP DATABASE kill_a WITH (FORCE)`, `CREATE DATABASE kill_a`)
				d := tgtDB(t, "postgres", "kill_a")
				sqlAll(t, d, `CREATE TABLE public.items AS SELECT generate_series(1, 5)`)
				require.NoError(t, d.Close(context.Background()))
				return true
			}, false)
			m := p.run(t, kind.path, kind.body(e))
			require.Equal(t, "failed", m.Status)
			t.Log(m.Error)
			for range 2 {
				require.Contains(t, one[string](t, e.tgt, databasesNow), "kill_a", "the database of somebody else is gone")
				require.Equal(t, 5, dataHere(t, "kill_a"))
				if kind.existing {
					require.Equal(t, 42, dataHere(t, migrate.ReplacedName("kill_a")), "the original is safe")
				}
				require.NoError(t, p.st.Close())
				p = startAgain(t, dir, false)
			}
			require.NoError(t, p.st.Close())
		})
	}
}

// What a stopped import left is on the list with its state, and one button removes it.
func TestUnfinishedCopyCanBeRemovedInThePanelIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"single", "trusted", "trusted empty", "server"} {
		t.Run(name, func(t *testing.T) {
			kind := kindOf(name)
			p, dir := e.fresh(t, name)
			before := one[string](t, e.tgt, databasesNow)
			p.stopAt(func(text string) bool { return restores(text, "kill_a") }, true)
			require.Equal(t, "failed", p.run(t, kind.path, kind.body(e)).Status)
			require.NoError(t, p.st.Close())
			p = startAgain(t, dir, false)
			defer p.st.Close()
			for _, l := range p.leftoverList(t) {
				p.removeLeft(t, l.Database)
			}
			require.Equal(t, before, one[string](t, e.tgt, databasesNow))
			require.Empty(t, p.leftoverList(t))
		})
	}
}

// After a power failure the panel can be up before PostgreSQL. What it could not set right at
// its start, it sets right as soon as PostgreSQL answers, without another start.
func TestPanelStartsBeforePostgresIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, kind := range killKinds {
		t.Run(kind.name, func(t *testing.T) {
			p, dir := e.fresh(t, kind.name)
			before := one[string](t, e.tgt, databasesNow)
			p.stopAt(func(text string) bool { return restores(text, "kill_a") }, true)
			require.Equal(t, "failed", p.run(t, kind.path, kind.body(e)).Status)
			require.NoError(t, p.st.Close())
			p = startAgain(t, dir, true)
			defer p.st.Close()
			if !kind.inPlace { // that one makes no copy
				require.NotEqual(t, before, one[string](t, e.tgt, databasesNow), "nothing was left to set right")
			}
			p.goOn()
			settle(t, p.Server)
			if kind.existing {
				require.Equal(t, 42, dataHere(t, "kill_a"), "the original is back")
			}
			for _, l := range p.leftoverList(t) {
				require.Equal(t, migrate.MadeDatabase, l.Kind)
				p.removeLeft(t, l.Database)
			}
			require.Equal(t, before, one[string](t, e.tgt, databasesNow))
		})
	}
}

// PostgreSQL finishes a CREATE DATABASE also when the panel that sent it is gone. If that
// takes longer than the panel's start, the copy appears under its random name afterwards.
func TestDatabaseThatComesAfterTheStartIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"", "kill_a"} { // "": the scratch copy of a check
		t.Run("for "+name, func(t *testing.T) {
			e.reset(t, killKinds[0])
			p := startPanel(t, t.TempDir())
			target, err := p.localTargetConn(t.Context())
			require.NoError(t, err)
			cluster, err := p.migrateEngine.ClusterID(t.Context(), target)
			require.NoError(t, err)
			const token = "0123456789abcdef"
			late, want := "indiepg_import_"+token, migrate.MadeDatabase
			if name == "" {
				name, want = late, leftoverCheck
			}
			id, err := p.st.InsertMigration(t.Context(), store.MigrationRecord{Mode: "direct_single", Status: "failed"})
			require.NoError(t, err)
			require.NoError(t, p.st.RecordImportObject(t.Context(), store.ImportObject{
				MigrationID: id, Token: token, Kind: migrate.MadeDatabase, Name: name, Cluster: cluster}))
			settle(t, p.Server)
			require.Empty(t, p.leftoverList(t))

			sqlAll(t, e.tgt, "CREATE DATABASE "+late+" ALLOW_CONNECTIONS false")
			left := p.leftoverList(t)
			require.Len(t, left, 1)
			require.Equal(t, late, left[0].Database)
			require.Equal(t, want, left[0].Kind)
			settle(t, p.Server)
			require.Empty(t, one[string](t, e.tgt, databasesNow))
			require.Empty(t, p.leftoverList(t))
			made, err := p.st.ListImportObjects(t.Context())
			require.NoError(t, err)
			require.Empty(t, made)
		})
	}
}

// The drop of an empty original comes after the import. It can fail or be cut off like any other.
func TestEmptyOriginalGoesAfterTheImportIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"empty", "trusted empty"} {
		for _, cut := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, invalid %v", name, cut), func(t *testing.T) {
				kind := kindOf(name)
				p, dir := e.fresh(t, name)
				m := p.run(t, kind.path, kind.body(e))
				require.Equal(t, "completed", m.Status, m.Error)
				require.Equal(t, 20000, dataHere(t, "kill_a"))
				require.Len(t, strings.Fields(one[string](t, e.tgt, databasesNow)), 2, "the original went during the import")
				require.False(t, one[bool](t, e.tgt, "SELECT bool_or(datallowconn) FROM pg_database WHERE datname LIKE 'indiepg_import_%'"), "somebody could still write into it")

				p.steps.before = func(text string) error {
					if !drops.MatchString(text) {
						return nil
					}
					if cut {
						if err := cutDrop(text); err != nil {
							return err
						}
					}
					return core.ExecError("stopped here")
				}
				_ = p.settleStoppedImports(t.Context())
				require.Len(t, strings.Fields(one[string](t, e.tgt, databasesNow)), 2)
				require.NoError(t, p.st.Close())

				// A panel that starts after this finds it on record.
				p = startAgain(t, dir, false)
				defer p.st.Close()
				require.NoError(t, p.settleStoppedImports(t.Context()))
				require.Equal(t, "kill_a", one[string](t, e.tgt, databasesNow))
				require.Empty(t, p.leftoverList(t))
				require.Equal(t, 20000, dataHere(t, "kill_a"))
			})
		}
	}
}

// A DROP DATABASE waits for a checkpoint, so it can run into its time limit while the panel
// goes on. The import is done all the same, and what stays can be removed in the panel.
func TestDropThatRunsOutOfTimeIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"single", "replace", "empty", "trusted replace"} {
		for _, cut := range []bool{false, true} {
			for at, ended := 1, false; !ended; at++ {
				t.Run(fmt.Sprintf("%s, drop %d, invalid %v", name, at, cut), func(t *testing.T) {
					kind := kindOf(name)
					p, _ := e.fresh(t, name)
					defer p.st.Close()
					seen := 0
					p.steps.before = func(text string) error {
						if !drops.MatchString(text) {
							return nil
						}
						if seen++; seen != at {
							return nil
						}
						if cut {
							if err := cutDrop(text); err != nil {
								return err
							}
						}
						return core.ExecError("stopped here")
					}
					m := p.run(t, kind.path, kind.body(e))
					p.goOn()
					ended = seen < at
					require.Equal(t, "completed", m.Status, m.Error)
					require.Equal(t, 20000, dataHere(t, "kill_a"))
					left := p.leftoverList(t)
					now := one[string](t, e.tgt, databasesNow)
					t.Logf("DROP %s %d invalid=%v: %s | %s | %+v", name, at, cut, now, strings.Join(m.Notes, " / "), left)
					// An empty original isn't dropped by the import but right after it, and isn't
					// shown unless that takes long.
					waiting := 0
					if name == "empty" {
						waiting = 1
					}
					require.Len(t, left, len(strings.Fields(now))-1-waiting, "something stayed and isn't listed")
					require.Equal(t, ended, len(left) == 0)
					// The panel looks every 30 seconds. It keeps what the person was told to decide on.
					if !cut {
						require.NoError(t, p.settleStoppedImports(t.Context()))
					}
					for _, l := range left {
						if l.Kind == migrate.MadeOriginal {
							require.Contains(t, strings.Join(m.Notes, " "), "previous copy of", "the record doesn't say what stayed")
							require.Equal(t, left, p.leftoverList(t), "the previous copy was deleted unasked")
							p.removeLeft(t, l.Database)
							continue
						}
						// The import is done, so this must not be called an unfinished copy.
						require.Equal(t, leftoverCheck, l.Kind)
						if cut {
							p.removeLeft(t, l.Database)
						}
					}
					require.Empty(t, p.leftoverList(t))
					require.NoError(t, p.settleStoppedImports(t.Context()))
					require.Equal(t, "kill_a", one[string](t, e.tgt, databasesNow))

					body := kind.body(e)
					body["overwrite"], body["confirm"] = true, "kill_a"
					m = p.run(t, kind.path, body)
					require.Equal(t, "completed", m.Status, m.Error)
					e.requireImported(t, kind, p)
				})
			}
		}
	}
}

// A stopped import may leave its database shut. The next import that succeeds opens it.
func TestRepeatOpensTheDatabaseIntegration(t *testing.T) {
	e := newKillEnv(t)
	for _, name := range []string{"single", "trusted"} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, Replace %v", name, replace), func(t *testing.T) {
				kind := kindOf(name)
				p, dir := e.fresh(t, name)
				sqlAll(t, e.tgt, `CREATE ROLE kill_app LOGIN`)
				p.stopAt(func(text string) bool { return restores(text, "kill_a") }, true)
				require.Equal(t, "failed", p.run(t, kind.path, kind.body(e)).Status)
				require.NoError(t, p.st.Close())
				p = startAgain(t, dir, false)
				defer p.st.Close()
				again := kind.body(e)
				again["overwrite"] = replace
				m := p.run(t, kind.path, again)
				require.Equal(t, "completed", m.Status, m.Error)
				require.True(t, one[bool](t, e.tgt, `SELECT has_database_privilege('kill_app', 'kill_a', 'CONNECT')`), "the imported database is shut")
			})
		}
	}
}

// While an import replaces a database, its app goes on writing. Every row that PostgreSQL
// confirmed must be in the original once the import has failed and given it back.
func TestAppWritesSurviveAFailedReplaceIntegration(t *testing.T) {
	e := newKillEnv(t)
	kind := kindOf("replace")
	for _, lost := range []bool{false, true} {
		for at, ended := 1, false; !ended; at++ {
			t.Run(fmt.Sprintf("command %d answer lost=%v", at, lost), func(t *testing.T) {
				p, _ := e.fresh(t, "replace")
				defer p.st.Close()
				seen, confirmed, failed := 0, 0, false
				write := func() {
					if app, err := tryConnect("kill_app", "kill_a"); err == nil {
						if _, err := app.Exec(context.Background(), `INSERT INTO public.items (id) VALUES ($1)`, 1_000_000+confirmed); err == nil {
							confirmed++
						}
						_ = app.Close(context.Background())
					}
				}
				stop := func(count bool) func(string) error {
					return func(text string) error {
						if !writes.MatchString(text) || strings.Contains(text, "--list") {
							return nil
						}
						if !failed {
							write()
						}
						if count {
							if seen++; seen == at {
								failed = true
								return core.ExecError("stopped here")
							}
						}
						return nil
					}
				}
				p.steps.before, p.steps.after = stop(!lost), stop(lost)
				m := p.run(t, kind.path, kind.body(e))
				p.goOn()
				ended = !failed
				settle(t, p.Server)
				c := tgtDB(t, "postgres", "kill_a")
				kept := one[int](t, c, `SELECT count(*)::int FROM public.items WHERE id >= 1000000`)
				all := one[int](t, c, `SELECT count(*)::int FROM public.items`) - kept
				t.Logf("APP %s: %d rows confirmed, %d kept, %d others", m.Status, confirmed, kept, all)
				require.Contains(t, []int{42, 20000}, all)
				if all == 42 {
					require.Equal(t, "failed", m.Status)
					require.Equal(t, confirmed, kept, "confirmed rows are gone")
				}
			})
		}
	}
}

// A database without a table is not always an empty one. An import that puts another in
// its place must keep what somebody has done to it, or leave it where it is.
func TestChangesInADatabaseWithoutTablesStayIntegration(t *testing.T) {
	e := newKillEnv(t)
	const (
		clean  = `SELECT lo_unlink(oid) FROM pg_largeobject_metadata WHERE oid = 424242`
		object = `SELECT lo_from_bytea(424242, 'old content')`
	)
	inTemplate := func(stmts ...string) {
		c := tgtDB(t, "postgres", "template1")
		defer func() { _ = c.Close(context.Background()) }()
		sqlAll(t, c, append([]string{clean, `DROP TABLE IF EXISTS from_template`}, stmts...)...)
	}
	defer inTemplate()
	content := `SELECT convert_from(lo_get(424242), 'UTF8') || coalesce(obj_description(424242, 'pg_largeobject'), '')`
	for _, c := range []struct{ what, template, options, change, state string }{
		{"nothing", object, "", "", content},
		{"large object", object, "", `SELECT lo_put(424242, 0, 'my')`, content},
		{"comment on a large object", object, "", `COMMENT ON LARGE OBJECT 424242 IS 'mine'`, content},
		{"rows", `CREATE TABLE from_template (v text)`, "", `INSERT INTO from_template VALUES ('mine')`, `SELECT coalesce(string_agg(v, ','), '') FROM from_template`},
		{"comment on it", "", "", `COMMENT ON DATABASE kill_a IS 'mine'`,
			`SELECT coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = 'kill_a'`},
		{"locale", "", ` TEMPLATE template0 LOCALE 'C'`, "", `SELECT datcollate::text FROM pg_database WHERE datname = 'kill_a'`},
		{"rights on a built-in function", "", "", `REVOKE EXECUTE ON FUNCTION pg_sleep(float8) FROM PUBLIC`,
			`SELECT has_function_privilege('kill_app', 'pg_sleep(float8)', 'EXECUTE')::text`},
	} {
		for _, name := range []string{"trusted empty", "empty"} {
			t.Run(name+" "+c.what, func(t *testing.T) {
				kind := kindOf(name)
				p, _ := e.fresh(t, name)
				defer p.st.Close()
				if c.template == "" {
					inTemplate()
				} else {
					inTemplate(c.template)
				}
				sqlAll(t, e.tgt, `DROP DATABASE kill_a`, `CREATE DATABASE kill_a OWNER kill_app`+c.options)
				db := tgtDB(t, "postgres", "kill_a")
				if c.change != "" {
					sqlAll(t, db, c.change)
				}
				before := one[string](t, db, c.state)
				require.NoError(t, db.Close(context.Background()))
				m := p.run(t, kind.path, kind.body(e))
				t.Logf("%s %s", m.Status, m.Error)
				require.Equal(t, before, one[string](t, tgtDB(t, "postgres", "kill_a"), c.state))
				// A table asks for a Replace, and that for the name of the database.
				if name == "empty" && c.what != "rows" || c.what == "nothing" || c.what == "comment on it" {
					require.Equal(t, "completed", m.Status, m.Error)
				}
			})
		}
	}
}
