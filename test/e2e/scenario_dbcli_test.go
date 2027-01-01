//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/venkatesh-sekar/indiepg/test/e2e/harness"
)

const (
	dbStateDir = "/var/lib/indiepg"
	dbLockFile = dbStateDir + "/dbadmin.lock"
	pgPort     = "5432"
	poolPort   = "6432"
)

// TestDBCommands runs every "indiepg db" command as an admin or a script would,
// next to a running panel, and checks the result where it counts: in Postgres,
// through real logins on 5432 and 6432, and in the panel's API.
//
// Two things are checked all the time: no command restarts or reloads Postgres
// or restarts PgBouncer, and a transaction that an app has open through the
// pooler goes on. At the end, every place a password could have ended up in is
// searched for all the passwords the test used.
func TestDBCommands(t *testing.T) {
	t.Parallel()

	env := harness.Up(t, harness.Options{Image: harness.ImagePreinstalled})
	b := newDBBox(t, env)

	// Have Postgres write down everything it is told, for the search at the end.
	require.NoError(t, env.PG.Exec("ALTER SYSTEM SET log_statement = 'all'"))
	require.NoError(t, env.PG.Exec("ALTER SYSTEM SET shared_preload_libraries = 'pg_stat_statements'"))
	b.sh("systemctl stop indiepg 'postgresql*'")
	b.keepPostgresInMemory()
	// The panel first: it serves without Postgres and connects once Postgres is there.
	b.sh("systemctl start indiepg")
	env.AwaitReady(5 * time.Minute)
	require.NoError(t, env.Panel.Login(harness.AdminPassword))
	require.Error(t, env.Panel.GET("/api/databases", nil), "Postgres does not run yet")
	b.sh("systemctl start postgresql")
	harness.Await(t, 5*time.Minute, time.Second, "Postgres after the restart", func() (bool, error) {
		return env.PG.Exec("SELECT 1") == nil, nil
	})
	env.AwaitPanelConnected()

	shop, err := b.panelCreate("shop", false)
	require.NoError(t, err)
	b.enablePooler([]string{"shop_app", "shop_readonly"}, []string{"shop"})
	b.requireLogins(shop, pgPort, poolPort)

	b.vitals = b.readVitals()
	stopSampling := b.sampleProcesses()
	session := b.session(poolPort, "shop", "shop_app", shop.app)
	transaction := session.say("BEGIN; SELECT pg_backend_pid(), txid_current();")

	for _, part := range []struct {
		name string
		run  func(*dbBox)
	}{
		{"create", dbCreate},
		{"refusals", dbRefusals},
		{"panel and command line", dbPanel},
		{"update", dbUpdate},
		{"add-readonly", dbAddReadonly},
		{"rotate-password", dbRotate},
		{"lock held", dbLockHeld},
		{"hangup and closed output", dbSignals},
		{"killed", dbKilled},
		{"same name at the same time", dbSameName},
	} {
		t.Run(part.name, func(t *testing.T) {
			b.t = t
			part.run(b)
		})
		b.t = t
		require.Equal(t, transaction, session.say("SELECT pg_backend_pid(), txid_current();"),
			"the open transaction on shop must survive: %s", part.name)
		require.Equal(t, b.vitals, b.readVitals(), "nothing may restart or reload Postgres: %s", part.name)
	}

	session.say("INSERT INTO e2e_notes VALUES ('kept'); COMMIT; SELECT 'committed';")
	require.Equal(t, "1", b.scalar("shop", "SELECT count(*) FROM e2e_notes WHERE note = 'kept'"))
	b.requireLogins(shop, pgPort, poolPort)
	b.requireNoLeaks(stopSampling)
}

func dbCreate(b *dbBox) {
	t := b.t
	myapp := b.newLogins("myapp")
	create := []string{"create", "myapp", "--pool", "--passwords-stdin"}

	b.changesNothing(func() {
		a := b.dryRun("create", "myapp", "--pool")
		require.Equal(t, "myapp", a.get("database.name"))
	})

	a := b.db(0, myapp.stdin(), create...)
	require.True(t, a.Changed)
	require.Equal(t, "ready", a.get("database.state"))
	require.Equal(t, "myapp_owner", a.get("database.owner"))
	require.Equal(t, poolPort, a.get("connection.pooler_port"))
	b.requireAudit("cli", "create_new_app", "myapp", "success")
	b.requireLogins(myapp, pgPort, poolPort)
	require.Equal(t, "f", b.scalar("postgres", "SELECT rolcanlogin FROM pg_roles WHERE rolname = 'myapp_owner'"))

	b.changesNothing(func() {
		a = b.db(0, myapp.stdin(), create...)
		require.False(t, a.Changed, "the same command again has nothing to do")
		b.db(9, b.newLogins("myapp").stdin(), create...) // other passwords
	})
	b.requireAudit("cli", "create_new_app", "myapp", "failure")
	b.requireLogins(myapp, pgPort, poolPort)
	b.logins["myapp"] = myapp

	// Without --passwords-stdin the passwords are generated, into a file for root.
	const file = "/root/indiepg-scratch-app-credentials.json"
	a = b.db(0, "", "create", "scratch")
	require.Equal(t, file, a.get("credentials_file"))
	require.Equal(t, "600 root:root", b.sh("stat -c '%a %U:%G' "+file))
	b.requireLogins(b.savedLogins("scratch"), pgPort)
	require.False(t, b.db(0, "", "create", "scratch").Changed)
}

func dbRefusals(b *dbBox) {
	t := b.t
	good := b.newPassword("bad standard input")
	require.NoError(t, b.env.PG.Exec("CREATE DATABASE byhand"))

	b.changesNothing(func() {
		require.Equal(t, "foreign", b.state("byhand"))
		b.db(9, b.newLogins("byhand").stdin(), "create", "byhand", "--passwords-stdin")

		for _, stdin := range []string{
			"", good, "[]", `{}`,
			`{"app":"` + good + `"}`,
			`{"app":"` + good + `","readonly":"short"}`,
			`{"app":"` + good + `","readonly":"` + good + ` with spaces"}`,
			`{"app":"` + good + `","readonly":7}`,
			`{"` + good + `":"app","readonly":"` + good + `"}`,
			`{"app":"` + good + `","readonly":"` + good + `","owner":"` + good + `"}`,
			`{"app":"` + good + `","readonly":"` + good + `"} {}`,
		} {
			b.db(3, stdin, "create", "refused", "--passwords-stdin")
		}
		require.Equal(t, "absent", b.state("refused"))

		b.db(3, "", "create", "Not-A-Name")
		b.db(3, "", "update", "myapp") // nothing to change
		b.db(3, "", "list", "--no-such-flag")
		b.db(8, "", "show", "nosuch")
		b.db(8, "", "update", "nosuch", "--connection-limit", "5")
		b.db(8, "", "add-readonly", "nosuch")
		b.db(8, "", "rotate-password", "nosuch_app", "--confirm", "nosuch_app")

		b.db(3, "", "list", "--state", "/root/nosuch.db")
		b.db(3, "", "create", "refused", "--state", "/root/nosuch.db")
		b.sh("test ! -e /root/nosuch.db")

		asPostgres := []string{"runuser", "-u", "postgres", "--"}
		require.Equal(t, 3, b.cli(asPostgres, "", "list").exit, "only root may")
		require.Equal(t, 3, b.cli(asPostgres, "", "create", "refused").exit, "only root may")
	})
	require.NoError(t, b.env.PG.Exec("DROP DATABASE byhand"))
}

// dbPanel: what one of the two made, the other lists and manages.
func dbPanel(b *dbBox) {
	t := b.t
	myapp := b.logins["myapp"]

	// The panel and a database of the command line.
	require.Contains(t, b.panelDatabases(), "myapp owned by myapp_owner")
	require.Subset(t, b.panelRoles(), []string{"myapp_app login", "myapp_readonly login", "myapp_owner"})
	rows := b.scalar("myapp", "SELECT count(*) FROM e2e_notes")
	require.Equal(t, rows, fmt.Sprint(b.panelTotal("myapp", "public", "e2e_notes")))
	old := myapp.app
	myapp.app = b.panelRotate("myapp_app")
	b.requireAudit("admin", "rotate_password", "myapp_app", "success")
	b.requireRefused("myapp", "myapp_app", old, pgPort, poolPort)
	b.requireLogins(myapp, pgPort, poolPort)
	b.logins["myapp"] = myapp

	// The command line and a database of the panel.
	billing, err := b.panelCreate("billing", true)
	require.NoError(t, err)
	require.Equal(t, "ready", b.state("billing"))
	a := b.db(0, "", "show", "billing")
	require.Equal(t, "true", a.get("database.pooled"))
	require.Contains(t, a.stdout, `"billing_readonly"`)
	b.requireLogins(billing, pgPort, poolPort)
	old, billing.app = billing.app, b.newPassword("billing_app")
	b.db(0, passwordJSON(billing.app), "rotate-password", "billing_app", "--confirm", "billing_app", "--passwords-stdin")
	b.requireAudit("cli", "rotate_password", "billing_app", "success")
	b.requireRefused("billing", "billing_app", old, pgPort, poolPort)
	b.requireLogins(billing, pgPort, poolPort)
	require.True(t, b.db(0, "", "update", "billing", "--connection-limit", "30", "--add-extension", "citext").Changed)

	// To delete a database, use the panel.
	require.Equal(t, "ready", b.state("scratch"))
	require.ElementsMatch(t, []string{"scratch_app", "scratch_readonly", "scratch_owner"}, b.panelDropDatabase("scratch"))
	require.Equal(t, "absent", b.state("scratch"))

	// A deletion that still waits for its turn does not begin once its browser tab
	// is closed. One that has begun is carried through.
	b.db(0, b.newLogins("scratch").stdin(), "create", "scratch", "--passwords-stdin")
	oid := b.scalar("postgres", "SELECT oid FROM pg_database WHERE datname = 'scratch'")
	deleteAndCloseTab := func() {
		tab, closeTab := context.WithTimeout(t.Context(), 2*time.Second)
		defer closeTab()
		req, err := http.NewRequestWithContext(tab, http.MethodDelete, b.env.Panel.BaseURL+"/api/databases/scratch", strings.NewReader(`{"confirm":"scratch","oid":`+oid+`}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+b.env.Panel.Token())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Indiepg-Csrf", "1")
		_, err = http.DefaultClient.Do(req)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	release := b.holdLock()
	deleteAndCloseTab()
	release()
	b.db(0, "", "update", "scratch", "--connection-limit", "20") // has the next turn
	require.Contains(t, b.panelDatabases(), "scratch owned by scratch_owner")

	const waiting = "SELECT count(*) FROM pg_stat_activity WHERE query LIKE 'ALTER DATABASE%RENAME%' AND wait_event_type = 'Lock'"
	other := b.talk("runuser", "-u", "postgres", "--", "psql", "-XAtq", "-d", "postgres")
	_, err = io.WriteString(other.in, "BEGIN; COMMENT ON DATABASE scratch IS NULL; SELECT 'held';\n")
	require.NoError(t, err)
	require.Equal(t, "held", other.line())
	deleteAndCloseTab()
	require.NoError(t, harness.Poll(time.Minute, time.Second, func() (bool, error) { return b.scalar("postgres", waiting) == "1", nil }))
	require.NoError(t, other.in.Close())
	require.NoError(t, harness.Poll(time.Minute, time.Second, func() (bool, error) {
		return !slices.Contains(b.panelDatabases(), "scratch owned by scratch_owner"), nil
	}))
	require.NoError(t, harness.Poll(time.Minute, time.Second, func() (bool, error) {
		return b.audit()[0] == auditRow{"admin", "drop_database", "scratch", "success"}, nil
	}))
	require.Equal(t, "0", b.scalar("postgres", "SELECT count(*) FROM pg_database WHERE oid = "+oid))

	// Without the object id, as from a page of an older version, nothing is deleted.
	cutoff := b.newLogins("cutoff")
	b.db(0, cutoff.stdin(), "create", "cutoff", "--passwords-stdin")
	resp, err := b.env.Panel.Do(http.MethodDelete, "/api/databases/cutoff", map[string]any{"confirm": "cutoff"})
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.Status)
	require.ErrorContains(t, resp.Err(), "reload")
	b.requireLogins(cutoff, pgPort)

	// Cut off right before the drop, a database has a name of its own. The running
	// panel gives it back.
	const aside = "indiepg_deleting_0123456789abcdef"
	mark := b.scalar("postgres", "SELECT s.system_identifier || '/' || d.oid || '/cutoff' FROM pg_control_system() s, pg_database d WHERE d.datname = 'cutoff'")
	b.superuser("postgres").say("BEGIN; ALTER DATABASE cutoff RENAME TO " + aside + "; ALTER DATABASE " + aside + " SET indiepg.deleting = '" + mark + "'; COMMIT; SELECT 1;")
	harness.Await(t, 3*time.Minute, time.Second, "the name to come back", func() (bool, error) {
		return slices.Contains(b.panelDatabases(), "cutoff owned by cutoff_owner"), nil
	})
	require.Equal(t, "0", b.scalar("postgres", "SELECT count(*) FROM pg_db_role_setting WHERE setconfig::text LIKE '%indiepg.deleting%'"))
	b.requireLogins(cutoff, pgPort)
	require.Len(t, b.panelDropDatabase("cutoff"), 3)

	// One that an older version left half deleted can be deleted.
	b.db(0, b.newLogins("halfgone").stdin(), "create", "halfgone", "--passwords-stdin")
	b.scalar("postgres", "UPDATE pg_database SET datconnlimit = -2 WHERE datname = 'halfgone' RETURNING 1")
	require.Contains(t, b.panelDatabases(), "halfgone owned by halfgone_owner")
	require.Len(t, b.panelDropDatabase("halfgone"), 3)
	require.NotContains(t, b.panelDatabases(), "halfgone owned by halfgone_owner")

	// A Pooler page from before the last change must not undo it.
	stale := map[string]any{"roles": []string{"myapp_app"}, "databases": []string{"myapp"}, "profile": "mixed",
		"loaded_roles": []string{"myapp_app"}, "loaded_databases": []string{"myapp"}}
	var refused *harness.PanelError
	require.ErrorAs(t, b.env.Panel.PostLong("/api/pooler/enable", stale, nil), &refused)
	require.Equal(t, http.StatusConflict, refused.Status)
	b.requireLogins(billing, pgPort, poolPort)
}

func dbUpdate(b *dbBox) {
	t := b.t
	myapp := b.logins["myapp"]
	limit := func() string {
		return b.scalar("postgres", "SELECT datconnlimit FROM pg_database WHERE datname = 'myapp'")
	}

	extension := []string{"update", "myapp", "--add-extension", "citext", "--connection-limit", "40"}
	b.changesNothing(func() { require.Contains(t, b.dryRun(extension...).stdout, `"planned"`) })
	require.True(t, b.db(0, "", extension...).Changed)
	b.requireAudit("cli", "update_database", "myapp", "success")
	require.Equal(t, "40", limit())
	require.Equal(t, "1", b.scalar("myapp", "SELECT count(*) FROM pg_extension WHERE extname = 'citext'"))
	require.False(t, b.db(0, "", extension...).Changed)
	b.db(0, "", "update", "myapp", "--connection-limit", "none")
	require.Equal(t, "-1", limit())

	unpool := []string{"update", "myapp", "--pool", "off", "--connection-limit", "20"}
	b.changesNothing(func() {
		for _, a := range []dbAnswer{b.dryRun(unpool...), b.db(4, "", unpool...)} {
			require.NotNil(t, a.Confirm)
			require.Equal(t, "myapp", a.Confirm.Value)
			require.Contains(t, a.Confirm.Reason, poolPort)
		}
		b.db(4, "", append(unpool, "--confirm", "shop")...)
	})
	b.requireLogins(myapp, pgPort, poolPort)

	require.True(t, b.db(0, "", append(unpool, "--confirm", "myapp")...).Changed)
	b.requireLogins(myapp, pgPort)
	out, exit := b.psql(poolPort, "myapp", "myapp_app", myapp.app, "SELECT 1")
	require.NotZero(t, exit, "myapp must be gone from the pooler: %s", out)
	require.True(t, b.db(0, "", "update", "myapp", "--pool", "on", "--connection-limit", "none").Changed)
	b.requireLogins(myapp, pgPort, poolPort)
}

func dbAddReadonly(b *dbBox) {
	t := b.t
	myapp := b.logins["myapp"]
	migrate := func(schema string) {
		out, exit := b.psql(pgPort, "myapp", "myapp_app", myapp.app,
			"CREATE SCHEMA "+schema+"; CREATE TABLE "+schema+".items (v int); INSERT INTO "+schema+".items VALUES (1), (2)")
		require.Zero(t, exit, out)
	}
	requireReads := func(role, pw, schema string, ports ...string) {
		t.Helper()
		for _, port := range ports {
			out, exit := b.psql(port, "myapp", role, pw, "SELECT count(*) FROM "+schema+".items")
			require.Zero(t, exit, "%s on %s: %s", role, port, out)
			require.Equal(t, "2", out)
			out, exit = b.psql(port, "myapp", role, pw, "DELETE FROM "+schema+".items")
			require.NotZero(t, exit, "%s must not write", role)
			require.Contains(t, out, "permission denied")
		}
	}

	migrate("before")
	reports := b.newPassword("myapp_reports")
	stdin := `{"readonly":"` + reports + `"}`
	add := []string{"add-readonly", "myapp", "--login", "myapp_reports", "--passwords-stdin"}
	b.changesNothing(func() { b.dryRun("add-readonly", "myapp", "--login", "myapp_reports") })
	a := b.db(0, stdin, add...)
	require.True(t, a.Changed)
	require.Equal(t, "false", a.get("pooled"))
	require.Contains(t, strings.Join(a.Warnings, "\n"), "--pool on")
	b.requireAudit("cli", "create_readonly_user", "myapp_reports", "success")
	migrate("after")
	b.changesNothing(func() {
		require.False(t, b.db(0, stdin, add...).Changed)
		b.db(9, `{"readonly":"`+b.newPassword("myapp_reports, wrong")+`"}`, add...)
	})

	b.db(0, "", "update", "myapp", "--pool", "on") // as the warning says
	for _, schema := range []string{"before", "after"} {
		requireReads("myapp_reports", reports, schema, pgPort, poolPort)
		requireReads("myapp_readonly", myapp.readonly, schema, pgPort, poolPort)
	}
}

func dbRotate(b *dbBox) {
	t := b.t
	myapp := b.logins["myapp"]
	old := myapp.app
	myapp.app = b.newPassword("myapp_app")
	rotate := []string{"rotate-password", "myapp_app", "--passwords-stdin"}

	b.changesNothing(func() {
		b.dryRun("rotate-password", "myapp_app")
		require.Equal(t, "myapp_app", b.db(4, passwordJSON(myapp.app), rotate...).Confirm.Value)
	})
	b.requireRefused("myapp", "myapp_app", myapp.app, pgPort, poolPort)

	rotate = append(rotate, "--confirm", "myapp_app")
	require.True(t, b.db(0, passwordJSON(myapp.app), rotate...).Changed)
	b.requireAudit("cli", "rotate_password", "myapp_app", "success")
	b.requireRefused("myapp", "myapp_app", old, pgPort, poolPort)
	b.requireLogins(myapp, pgPort, poolPort)
	require.False(t, b.db(0, passwordJSON(myapp.app), rotate...).Changed)
	b.logins["myapp"] = myapp
}

// dbLockHeld: while somebody else changes something, both the command line and
// the panel say "busy" after a while, and reading still works.
func dbLockHeld(b *dbBox) {
	t := b.t
	release := b.holdLock()
	b.changesNothing(func() {
		b.db(0, "", "list")
		b.dryRun("update", "myapp", "--connection-limit", "12")

		var wg sync.WaitGroup
		wg.Go(func() {
			a := b.cli(nil, "", "update", "myapp", "--connection-limit", "12")
			assert.Equal(t, 11, a.exit, "%s%s", a.stdout, a.stderr)
			assert.False(t, a.Changed)
		})
		wg.Go(func() {
			err := b.env.Panel.PostLong("/api/roles/myapp_app/rotate", map[string]any{}, nil)
			var refused *harness.PanelError
			if assert.ErrorAs(t, err, &refused) {
				assert.Equal(t, http.StatusConflict, refused.Status, "%v", err)
			}
		})
		wg.Wait()
	})
	release()
	b.requireLogins(b.logins["myapp"], pgPort, poolPort)
}

// dbSignals: a password change that has nobody left to talk to must not stop
// halfway, with the new password in Postgres and the old one in the pooler.
func dbSignals(b *dbBox) {
	t := b.t
	const rotate = "indiepg db rotate-password myapp_app --confirm myapp_app --passwords-stdin --json --log-level debug"
	for _, way := range []struct{ name, script string }{
		{"reader gone", rotate + ` 2>&1 | true; exit ${PIPESTATUS[0]}`},
		{"output closed", rotate + ` >&- 2>&-`},
		// Hung up on while it waits for the lock, and from then on until it ends.
		{"hangup", `
			exec 3<&0
			` + rotate + ` <&3 >/dev/null 2>&1 & pid=$!
			until ls -l /proc/$pid/fd | grep -q ` + dbLockFile + `; do sleep 0.05; done
			while ls -l /proc/$pid/fd | grep -q socket:; do sleep 0.05; done # it holds no connection meanwhile
			kill -HUP $pid && echo waiting
			while kill -HUP $pid 2>/dev/null; do sleep 0.01; done
			wait $pid`},
	} {
		myapp := b.logins["myapp"]
		old := myapp.app
		myapp.app = b.newPassword("myapp_app, " + way.name)
		cmd := b.command("bash", "-c", way.script)
		cmd.Stdin = strings.NewReader(passwordJSON(myapp.app))
		if way.name == "hangup" {
			release := b.holdLock()
			out, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			line, err := bufio.NewReader(out).ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "waiting\n", line)
			release()
			require.NoError(t, cmd.Wait(), way.name)
		} else {
			require.NoError(t, cmd.Run(), way.name)
		}
		b.requireAudit("cli", "rotate_password", "myapp_app", "success")
		b.requireRefused("myapp", "myapp_app", old, pgPort, poolPort)
		b.requireLogins(myapp, pgPort, poolPort)
		b.logins["myapp"] = myapp
	}
}

// dbKilled kills "db create", twice at a chosen moment and then at random ones. The
// same command again must finish the job, whatever was done by then.
func dbKilled(b *dbBox) {
	t := b.t
	b.unpool("billing")
	create := func(name string) []string {
		return []string{"indiepg", "db", "create", name, "--pool", "--extension", "citext", "--passwords-stdin", "--json"}
	}
	full := b.newLogins("crash0")
	began := time.Now()
	out, errs, exit := b.exec(full.stdin(), create("crash0")...)
	took := time.Since(began)
	b.keep(out + errs)
	require.Zero(t, exit, errs)
	b.unpool("crash0")

	finish := func(l dbLogins) {
		// Exit 12 is allowed first, while Postgres still carries out what the
		// killed command sent: its own advice is to run the same again.
		var a dbAnswer
		require.NoError(b.t, harness.Poll(5*time.Minute, time.Second, func() (bool, error) {
			a = b.cli(nil, l.stdin(), create(l.db)[2:8]...)
			return a.exit != 12, nil
		}))
		require.Zero(b.t, a.exit, a.stdout)
		require.Equal(b.t, "ready", a.get("database.state"))
		b.requireLogins(l, pgPort, poolPort)
		b.unpool(l.db)
	}

	for _, want := range []string{"absent", "partial"} {
		t.Run(want, func(t *testing.T) {
			b.t = t
			l := b.newLogins("half" + want)
			state, output := b.killHalfway(l, create(l.db), want == "partial")
			b.keep(output)
			require.Equal(t, want, state)
			finish(l)
		})
	}

	for i := 1; i <= 7; i++ {
		name := fmt.Sprintf("crash%d", i)
		t.Run(name, func(t *testing.T) {
			b.t = t
			l := b.newLogins(name)
			// Spread over the whole command, and random within each part.
			delay := time.Duration((float64(i%7) + mathrand.Float64()) / 7 * float64(took))
			kill := []string{"timeout", "--foreground", "-s", "KILL", fmt.Sprintf("%.3f", delay.Seconds())}
			began := time.Now()
			out, errs, exit := b.exec(l.stdin(), append(kill, create(name)...)...)
			b.keep(out + errs)
			if exit == 0 {
				took = min(took, time.Since(began))
			}
			state := b.state(name)
			t.Logf("exit %d after %s of %s, then %s", exit, delay.Round(time.Millisecond), took.Round(time.Millisecond), state)
			require.Contains(t, []int{0, 137}, exit)
			require.Contains(t, []string{"absent", "partial", "ready"}, state)
			finish(l)
		})
	}
	b.t = t
}

// killHalfway kills create once it waits for this test: until nobody uses template1,
// before it creates the database, or for the mark that the app is ready, the last thing
// it writes. It returns the state of the database then, and what the command wrote.
func (b *dbBox) killHalfway(l dbLogins, create []string, atTheEnd bool) (state, output string) {
	t := b.t
	template := b.superuser("template1")
	require.Equal(t, "1", template.say("SELECT 1;"))

	const inBackground = `exec 3<&0; "$@" <&3 >/run/killed.log 2>&1 3<&- & echo $!; wait $!; exit 0`
	command := b.talk(append([]string{"bash", "-c", inBackground, "bash"}, create...)...)
	_, err := io.WriteString(command.in, l.stdin())
	require.NoError(t, err)
	require.NoError(t, command.in.Close())
	pid := command.line()

	owner := "'" + l.db + "_owner'"
	harness.Await(t, time.Minute, 100*time.Millisecond, "the owner role", func() (bool, error) {
		return b.scalar("postgres", "SELECT count(*) FROM pg_roles WHERE rolname = "+owner) == "1", nil
	})
	if atTheEnd {
		mark := b.superuser("postgres")
		require.Equal(t, "1", mark.say(`BEGIN; SELECT count(*) FROM (SELECT FROM pg_shdescription
			WHERE classoid = 'pg_authid'::regclass AND objoid = `+owner+`::regrole FOR UPDATE) held;`))
		_ = template.in.Close()
		waiting := "FROM pg_stat_activity WHERE " + mark.say("SELECT pg_backend_pid();") + " = ANY (pg_blocking_pids(pid))"
		harness.Await(t, time.Minute, 100*time.Millisecond, "the command to wait for the mark", func() (bool, error) {
			return b.scalar("postgres", "SELECT count(*) "+waiting) == "1", nil
		})
		defer func() {
			require.Equal(t, "t", b.scalar("postgres", "SELECT pg_terminate_backend(pid, 10000) "+waiting))
			_ = mark.in.Close()
		}()
	} else {
		defer func() { _ = template.in.Close() }()
	}
	b.sh("kill -KILL " + pid)
	return b.state(l.db), b.sh("cat /run/killed.log")
}

// superuser is a session of postgres itself.
func (b *dbBox) superuser(db string) *dialogue {
	b.t.Helper()
	return b.talk("runuser", "-u", "postgres", "--", "psql", "-tAqX", "-v", "ON_ERROR_STOP=1", "-d", db)
}

// dbSameName: the panel and the command line create the same database at once.
func dbSameName(b *dbBox) {
	t := b.t
	won := map[string]int{}
	for i, wait := range []struct{ cli, panel string }{{"1", "0"}, {"0.2", "0"}, {"0", "0"}, {"0", "0.2"}, {"0", "1"}} {
		name := fmt.Sprintf("race%d", i)
		fromCLI := b.newLogins(name)
		var fromPanel dbLogins
		var panelErr error
		var answer dbAnswer
		var wg sync.WaitGroup
		wg.Go(func() {
			b.exec("", "sleep", wait.cli)
			answer = b.cli(nil, fromCLI.stdin(), "create", name, "--pool", "--passwords-stdin")
		})
		wg.Go(func() {
			b.exec("", "sleep", wait.panel)
			fromPanel, panelErr = b.panelCreate(name, true)
		})
		wg.Wait()

		winner := fromCLI
		if answer.exit == 0 {
			var refused *harness.PanelError
			require.ErrorAs(t, panelErr, &refused, "both say they created %s", name)
			require.Contains(t, []int{http.StatusBadRequest, http.StatusConflict}, refused.Status, "%v", panelErr)
			won["command line"]++
		} else {
			require.NoError(t, panelErr, "nobody created %s: %s", name, answer.stdout)
			// It exists, or on a slow disk the panel was not done with it in time.
			require.Contains(t, []int{9, 11, 12}, answer.exit, answer.stdout)
			winner = fromPanel
			won["panel"]++
		}
		require.Equal(t, "ready", b.state(name))
		b.requireLogins(winner, pgPort, poolPort)
		b.unpool(name)
	}
	require.Len(t, won, 2, "each must have been first at least once: %v", won)
}

// requireNoLeaks searches everything that keeps text for the passwords. That
// the search works at all is proven with a word that is put in every place.
func (b *dbBox) requireNoLeaks(stopSampling func() string) {
	b.t.Helper()
	const marker = "not_a_secret_but_a_marker"
	b.db(8, "", "rotate-password", marker, "--confirm", marker)  // process list, output, Postgres log, audit log
	b.scalar("postgres", `SELECT 1 AS "`+marker+`" WHERE false`) // pg_stat_statements
	b.sh("echo " + marker + " | systemd-cat")
	var audit json.RawMessage
	require.NoError(b.t, b.env.Panel.GET("/api/audit?limit=500", &audit))

	places := map[string]string{
		"process list":       stopSampling(),
		"output":             b.printed.String(),
		"Postgres log":       b.sh("cat /var/log/postgresql/*"),
		"pg_stat_statements": b.scalar("postgres", "SELECT string_agg(query, E'\n') FROM pg_stat_statements"),
		"journal":            b.sh("journalctl --sync; journalctl --no-pager --all -o cat"),
		"audit log":          string(audit),
		"panel state":        b.sh("cat " + dbStateDir + "/*"),
	}
	for place, text := range places {
		require.Contains(b.t, text, marker, "the search must look in the right place: %s", place)
		for pw, use := range b.passwords {
			require.False(b.t, strings.Contains(text, pw), "the password of %s is in: %s", use, place)
		}
	}
	b.t.Logf("searched %d places for %d passwords", len(places), len(b.passwords))
}

// TestUpdateChangesNothing rehearses the update of a server from the last release
// without the db commands to this version, and back.
//
//  1. The old version runs with two databases, a pooler and backups.
//  2. The new binary is on disk while the old panel still runs: a command that
//     writes is refused, because the old panel does not know the lock. One that
//     reads works, and adds the new, empty table to the panel's state file.
//  3. After the restart, everything outside the panel is as it was.
//  4. Every db command runs once, and a backup.
//  5. Back on the old version, all of it still works.
//
// The old version is downloaded with scripts/install.sh; E2E_OLD_BINARY names a
// local file to use instead.
func TestUpdateChangesNothing(t *testing.T) {
	t.Parallel()

	const oldVersion = "v0.20.0"
	env := harness.Up(t, harness.Options{Image: harness.ImageBase, SkipReadyWait: true})
	b := newDBBox(t, env)

	b.sh("mv /usr/local/bin/indiepg /root/indiepg-new; echo force-unsafe-io > /etc/dpkg/dpkg.cfg.d/e2e")
	b.keepPostgresInMemory()
	b.installOld(oldVersion)
	_, err := env.Install("--password", harness.AdminPassword)
	require.NoError(t, err)
	b.awaitPanel()

	_, err = env.Panel.ConfigureS3(harness.MinIOS3Config())
	require.NoError(t, err)
	b.requireBackup("full")
	shop, err := b.panelCreate("shop", false)
	require.NoError(t, err)
	wiki, err := b.panelCreate("wiki", false)
	require.NoError(t, err)
	b.enablePoolerOld([]string{"shop_app", "shop_readonly"}, []string{"shop"})
	b.requireLogins(shop, pgPort, poolPort)
	b.requireLogins(wiki, pgPort)

	direct := b.session(pgPort, "wiki", "wiki_app", wiki.app)
	pooled := b.session(poolPort, "shop", "shop_app", shop.app)
	const id = "SELECT pg_backend_pid(), txid_current();"
	directID, pooledID := direct.say("BEGIN; "+id), pooled.say("BEGIN; "+id)
	requireSessions := func() {
		t.Helper()
		require.Equal(t, directID, direct.say(id), "the open transaction on 5432 must survive")
		require.Equal(t, pooledID, pooled.say(id), "the open transaction on 6432 must survive")
	}

	b.vitals = b.readVitals()
	before := b.record()
	for _, name := range []string{"pg_hba.conf", "postgresql.auto.conf", "pgbouncer.ini", "userlist.txt", "pgbackrest.conf"} {
		require.Contains(t, before["files"], name)
	}

	// The new binary, and still the old panel.
	b.sh("install -m 0755 /root/indiepg-new /usr/local/bin/indiepg")
	myapp := b.newLogins("myapp")
	for _, write := range [][]string{
		{"create", "myapp", "--pool", "--passwords-stdin"},
		{"update", "shop", "--connection-limit", "20"},
		{"add-readonly", "shop", "--login", "shop_reports"},
		{"rotate-password", "shop_app", "--confirm", "shop_app"},
	} {
		a := b.db(4, myapp.stdin(), write...)
		require.Contains(t, a.Error.Message+a.Error.Hint, "restart", "it must say what to do")
		require.False(t, a.Changed)
	}
	require.Equal(t, before, b.record(), "a refused command must change nothing")

	// The first command that opens the panel's state file brings its schema up to date,
	// also one that only reads. This version adds one table; nothing else may differ.
	b.db(0, "", "list")
	b.db(0, "", "show", "shop")
	b.dryRun("create", "myapp", "--pool")
	updated := b.record()
	require.Equal(t, "0", b.scalarState("SELECT count(*) FROM import_objects"))
	rest := maps.Clone(updated)
	rest["panel schema"] = b.panelSchema("tbl_name <> 'import_objects'")
	require.Equal(t, before, rest, "reading and a dry run must change nothing else")

	b.sh("systemctl restart indiepg")
	b.awaitPanel()
	require.Equal(t, updated, b.record(), "the update must change nothing outside the panel")
	requireSessions()
	b.requireLogins(shop, pgPort, poolPort)
	b.requireLogins(wiki, pgPort)

	// Every command once, on a server with a past.
	require.Equal(t, "foreign", b.state("shop"), "a database of the old panel has no marker")
	require.Equal(t, "foreign", b.state("wiki"))
	b.db(0, myapp.stdin(), "create", "myapp", "--pool", "--passwords-stdin")
	b.requireLogins(myapp, pgPort, poolPort)
	b.db(0, "", "update", "wiki", "--pool", "on", "--add-extension", "citext", "--connection-limit", "50", "--repair-read-access")
	b.requireLogins(wiki, pgPort, poolPort)
	shop.readonly = b.newPassword("shop_readonly")
	b.db(0, passwordJSON(shop.readonly), "rotate-password", "shop_readonly", "--confirm", "shop_readonly", "--passwords-stdin")
	b.requireLogins(shop, pgPort, poolPort)
	reports := b.newPassword("shop_reports")
	b.db(0, `{"readonly":"`+reports+`"}`, "add-readonly", "shop", "--login", "shop_reports", "--passwords-stdin")
	b.db(0, "", "update", "shop", "--pool", "on")
	requireReports := func() {
		t.Helper()
		for _, port := range []string{pgPort, poolPort} {
			out, exit := b.psql(port, "shop", "shop_reports", reports, "SELECT count(*) > 0 FROM e2e_notes")
			require.Zero(t, exit, out)
			require.Equal(t, "t", out)
		}
	}
	requireReports()
	requireSessions()
	requireInPanel := func() {
		t.Helper()
		require.Subset(t, b.panelDatabases(), []string{"shop owned by shop_owner", "wiki owned by wiki_owner", "myapp owned by myapp_owner"})
		require.Subset(t, b.panelRoles(), []string{"myapp_app login", "myapp_readonly login", "shop_reports login"})
		require.NotZero(t, b.panelTotal("myapp", "public", "e2e_notes"))
		require.Contains(t, b.audit(), auditRow{Actor: "cli", Action: "create_new_app", Target: "myapp", Result: "success"})
	}
	requireInPanel()
	b.requireBackup("incr")

	// And back.
	before = b.record()
	b.sh("install -m 0755 /root/indiepg-old /usr/local/bin/indiepg; systemctl restart indiepg")
	b.awaitPanel()
	require.Equal(t, before, b.record(), "going back must change nothing outside the panel")
	requireSessions()
	requireInPanel()
	b.requireLogins(shop, pgPort, poolPort)
	b.requireLogins(wiki, pgPort, poolPort)
	b.requireLogins(myapp, pgPort, poolPort)
	requireReports()

	// The old panel gives only Postgres the new password. Its Pooler page does the rest.
	myapp.app = b.panelRotate("myapp_app")
	b.requireLogins(myapp, pgPort)
	b.enablePoolerOld([]string{"shop_app", "shop_readonly", "shop_reports", "wiki_app", "wiki_readonly", "myapp_app", "myapp_readonly"},
		[]string{"shop", "wiki", "myapp"})
	b.requireLogins(myapp, pgPort, poolPort)
	b.requireBackup("full")
}

// --- the server under test ---------------------------------------------------

// dbBox is a server with a panel, seen by an admin with a root shell.
type dbBox struct {
	t      *testing.T // of the part that runs
	env    *harness.Env
	vitals string              // compared after every command, once set
	logins map[string]dbLogins // by database, as they are now

	mu        sync.Mutex
	printed   strings.Builder   // all that the commands wrote
	passwords map[string]string // all ever used, and what for
}

func newDBBox(t *testing.T, env *harness.Env) *dbBox {
	return &dbBox{t: t, env: env, logins: map[string]dbLogins{}, passwords: map[string]string{}}
}

// dbLogins are the passwords of the two logins that come with a database.
type dbLogins struct{ db, app, readonly string }

func (l dbLogins) stdin() string {
	return fmt.Sprintf(`{"app":%q,"readonly":%q}`, l.app, l.readonly)
}

func passwordJSON(pw string) string { return fmt.Sprintf(`{"password":%q}`, pw) }

func (b *dbBox) newLogins(db string) dbLogins {
	return dbLogins{db, b.newPassword(db + "_app"), b.newPassword(db + "_readonly")}
}

func (b *dbBox) newPassword(use string) string {
	return b.remember(rand.Text()+"._~-", use)
}

func (b *dbBox) remember(pw, use string) string {
	assert.GreaterOrEqual(b.t, len(pw), 12, "the password of %s", use)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.passwords[pw] = use
	return pw
}

// savedLogins reads the credentials file that "db create" leaves.
func (b *dbBox) savedLogins(db string) dbLogins {
	b.t.Helper()
	var saved struct {
		Database  string
		Passwords map[string]string
	}
	raw := b.sh("cat /root/indiepg-" + db + "-app-credentials.json")
	require.NoError(b.t, json.Unmarshal([]byte(raw), &saved))
	require.Equal(b.t, db, saved.Database)
	return dbLogins{db, b.remember(saved.Passwords[db+"_app"], db+"_app"), b.remember(saved.Passwords[db+"_readonly"], db+"_readonly")}
}

// command runs a program as root on the server. Unlike the harness it leaves
// standard input free, which is where passwords go: never on a command line.
func (b *dbBox) command(argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(b.t.Context(), "docker", append([]string{"exec", "-i", b.env.PanelContainer()}, argv...)...)
	cmd.Env = append(os.Environ(), "DOCKER_CONTEXT=default")
	return cmd
}

func (b *dbBox) exec(stdin string, argv ...string) (stdout, stderr string, exit int) {
	var out, errs bytes.Buffer
	cmd := b.command(argv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errs
	if err := cmd.Run(); err != nil {
		var ended *exec.ExitError
		if exit = -1; assert.ErrorAs(b.t, err, &ended) {
			exit = ended.ExitCode()
		}
	}
	return out.String(), errs.String(), exit
}

// keep adds what a command wrote to the text that is searched for passwords.
func (b *dbBox) keep(output string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.printed.WriteString(output)
}

func (b *dbBox) sh(script string) string {
	b.t.Helper()
	out, errs, exit := b.exec("", "bash", "-c", script)
	require.Zero(b.t, exit, "%s: %s", script, errs)
	return strings.TrimSpace(out)
}

func (b *dbBox) scalar(db, query string) string {
	b.t.Helper()
	out, err := b.env.PG.ScalarDB(db, query)
	require.NoError(b.t, err)
	return out
}

// readVitals shows whether Postgres or PgBouncer was restarted, and whether
// Postgres was reloaded.
func (b *dbBox) readVitals() string {
	b.t.Helper()
	return b.sh(`head -n1 /var/lib/postgresql/*/main/postmaster.pid; systemctl show --value -p MainPID pgbouncer`) + "\n" +
		b.scalar("postgres", "SELECT pg_postmaster_start_time(), pg_conf_load_time()")
}

// --- the commands --------------------------------------------------------------

// dbAnswer is the JSON object a command prints, and its exit code.
type dbAnswer struct {
	exit           int
	stdout, stderr string

	Schema  int
	OK      bool
	Command string
	Changed bool
	DryRun  bool `json:"dry_run"`
	Data    map[string]any
	Steps   []struct{ Name, Detail, Status string }

	Warnings []string
	Confirm  *struct{ Value, Reason string }
	Error    *struct{ Code, Message, Hint string }
}

// get returns a value from data by its dotted path, as text.
func (a dbAnswer) get(path string) string {
	var v any = a.Data
	for _, key := range strings.Split(path, ".") {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return fmt.Sprint(v)
}

var dbExitCodes = map[int]string{
	1: "internal", 3: "validation", 4: "safety", 5: "exec", 8: "not_found", 9: "conflict", 10: "partial", 11: "busy", 12: "in_progress",
}

// cli runs "indiepg db", if need be through another program, and checks what is
// promised for every answer. It may be called from several goroutines.
func (b *dbBox) cli(through []string, stdin string, args ...string) dbAnswer {
	argv := append(append(append([]string{}, through...), "indiepg", "db"), args...)
	var a dbAnswer
	a.stdout, a.stderr, a.exit = b.exec(stdin, append(argv, "--json")...)
	b.keep(a.stdout + a.stderr)

	call := strings.Join(argv, " ") + "\n" + a.stdout + a.stderr
	out := json.NewDecoder(strings.NewReader(a.stdout))
	assert.NoError(b.t, out.Decode(&a), call)
	assert.ErrorIs(b.t, out.Decode(new(any)), io.EOF, "standard output holds exactly one JSON object: %s", call)
	assert.Equal(b.t, 1, a.Schema, call)
	assert.Equal(b.t, "db "+args[0], a.Command, call)
	assert.Equal(b.t, a.exit == 0, a.OK, call)
	if a.exit == 0 {
		assert.Nil(b.t, a.Error, call)
	} else if assert.NotNil(b.t, a.Error, call) {
		assert.Equal(b.t, dbExitCodes[a.exit], a.Error.Code, call)
		assert.NotEmpty(b.t, a.Error.Message, call)
	}
	return a
}

// db runs a command that must end with this exit code. No command may restart
// or reload Postgres, or restart PgBouncer.
func (b *dbBox) db(exit int, stdin string, args ...string) dbAnswer {
	b.t.Helper()
	a := b.cli(nil, stdin, args...)
	require.Equal(b.t, exit, a.exit, "indiepg db %s\n%s%s", strings.Join(args, " "), a.stdout, a.stderr)
	if b.vitals != "" {
		require.Equal(b.t, b.vitals, b.readVitals(), "indiepg db %s must not restart or reload Postgres", strings.Join(args, " "))
	}
	return a
}

// dryRun is allowed to plan, and to do nothing: it does not even leave a row in
// the audit log.
func (b *dbBox) dryRun(args ...string) dbAnswer {
	b.t.Helper()
	before := b.scalarState("SELECT count(*) FROM audit_log")
	a := b.db(0, "", append(args, "--dry-run")...)
	require.True(b.t, a.DryRun)
	require.False(b.t, a.Changed)
	require.Equal(b.t, before, b.scalarState("SELECT count(*) FROM audit_log"))
	return a
}

// state returns what list and show say about a database. They must agree; for a
// moment they may not, when Postgres still creates what a killed command began.
func (b *dbBox) state(name string) string {
	b.t.Helper()
	var listed, shown string
	require.NoError(b.t, harness.Poll(10*time.Second, 100*time.Millisecond, func() (bool, error) {
		listed, shown = "absent", "absent"
		databases, _ := b.db(0, "", "list").Data["databases"].([]any)
		require.NotEmpty(b.t, databases)
		for _, d := range databases {
			if d, _ := d.(map[string]any); d["name"] == name {
				listed = fmt.Sprint(d["state"])
			}
		}
		if a := b.cli(nil, "", "show", name); a.exit != 8 {
			require.Zero(b.t, a.exit, a.stdout)
			shown = a.get("database.state")
		}
		return listed == shown, nil
	}), "list and show must agree about %s", name)
	return shown
}

// keepPostgresInMemory moves the files of Postgres off the disk. No power cut is
// tested here, and on a slow disk the first write to each of its many files, with
// a copy-up and a sync, makes one CREATE DATABASE take minutes.
func (b *dbBox) keepPostgresInMemory() {
	b.t.Helper()
	b.sh(`mkdir -p /var/lib/postgresql && cp -a /var/lib/postgresql /run/pgdata &&
		mount --bind /run/pgdata /var/lib/postgresql`)
}

func (b *dbBox) unpool(name string) {
	b.t.Helper()
	b.db(0, "", "update", name, "--pool", "off", "--confirm", name)
}

// --- logins ------------------------------------------------------------------

const psqlWithPassword = `IFS= read -r PGPASSWORD; export PGPASSWORD
	port=$1 db=$2 role=$3; shift 3
	exec psql -h 127.0.0.1 -p "$port" -d "$db" -U "$role" -wtAqX -v ON_ERROR_STOP=1 "$@" 2>&1`

// psql logs in like an app and returns the output and the exit code.
func (b *dbBox) psql(port, db, role, pw, query string) (string, int) {
	out, errs, exit := b.exec(pw+"\n", "sh", "-c", psqlWithPassword, "sh", port, db, role, "-c", query)
	return strings.TrimSpace(out + errs), exit
}

// requireLogins proves that the app login can read and write, and the read-only
// one only read.
func (b *dbBox) requireLogins(l dbLogins, ports ...string) {
	b.t.Helper()
	for _, port := range ports {
		out, exit := b.psql(port, l.db, l.db+"_app", l.app,
			"CREATE TABLE IF NOT EXISTS e2e_notes (note text); INSERT INTO e2e_notes VALUES ('"+port+"')")
		require.Zero(b.t, exit, "%s_app on %s: %s", l.db, port, out)
		out, exit = b.psql(port, l.db, l.db+"_readonly", l.readonly, "SELECT count(*) > 0 FROM e2e_notes")
		require.Zero(b.t, exit, "%s_readonly on %s: %s", l.db, port, out)
		require.Equal(b.t, "t", out)
		out, exit = b.psql(port, l.db, l.db+"_readonly", l.readonly, "INSERT INTO e2e_notes VALUES ('no')")
		require.NotZero(b.t, exit, "%s_readonly on %s must not write", l.db, port)
		require.Contains(b.t, out, "permission denied")
	}
}

func (b *dbBox) requireRefused(db, role, pw string, ports ...string) {
	b.t.Helper()
	for _, port := range ports {
		out, exit := b.psql(port, db, role, pw, "SELECT 1")
		require.NotZero(b.t, exit, "%s on %s must not get in with this password", role, port)
		require.Contains(b.t, out, "authentication failed")
	}
}

// --- programs that keep running ----------------------------------------------

// dialogue is a program on the server that answers line by line.
type dialogue struct {
	t     *testing.T
	in    io.WriteCloser
	lines chan string
}

func (b *dbBox) talk(argv ...string) *dialogue {
	b.t.Helper()
	cmd := b.command(argv...)
	in, err := cmd.StdinPipe()
	require.NoError(b.t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(b.t, err)
	require.NoError(b.t, cmd.Start())
	d := &dialogue{b.t, in, make(chan string, 100)}
	go func() {
		defer close(d.lines)
		for lines := bufio.NewScanner(out); lines.Scan(); {
			d.lines <- lines.Text()
		}
		_ = cmd.Wait()
	}()
	b.t.Cleanup(func() { _ = in.Close() })
	return d
}

func (d *dialogue) line() string {
	d.t.Helper()
	select {
	case line, ok := <-d.lines:
		require.True(d.t, ok, "the program ended")
		return line
	case <-time.After(time.Minute):
		require.Fail(d.t, "no answer for a minute")
		return ""
	}
}

func (d *dialogue) say(line string) string {
	d.t.Helper()
	_, err := io.WriteString(d.in, line+"\n")
	require.NoError(d.t, err)
	return d.line()
}

// session is an app that stays connected.
func (b *dbBox) session(port, db, role, pw string) *dialogue {
	b.t.Helper()
	d := b.talk("sh", "-c", psqlWithPassword, "sh", port, db, role)
	_, err := io.WriteString(d.in, pw+"\n")
	require.NoError(b.t, err)
	return d
}

// holdLock takes the lock that everybody who changes databases needs.
func (b *dbBox) holdLock() (release func()) {
	b.t.Helper()
	d := b.talk("flock", dbLockFile, "sh", "-c", "echo locked; exec cat")
	require.Equal(b.t, "locked", d.line())
	return func() { _ = d.in.Close() }
}

// sampleProcesses collects the command lines on the server, over and over, until
// the returned function is called.
func (b *dbBox) sampleProcesses() (stop func() string) {
	var seen bytes.Buffer
	cmd := b.command("sh", "-c", `while [ ! -e /run/e2e-sampled ]; do
		ps axww -o args=
		cat /proc/[0-9]*/cmdline 2>/dev/null | tr '\000' '\n'
	done | awk '!seen[$0]++'`)
	cmd.Stdout = &seen
	require.NoError(b.t, cmd.Start())
	return func() string {
		b.sh("touch /run/e2e-sampled")
		require.NoError(b.t, cmd.Wait())
		return seen.String()
	}
}

// --- the panel -----------------------------------------------------------------

func (b *dbBox) panelCreate(db string, pooled bool) (dbLogins, error) {
	body := map[string]any{"database": db}
	if pooled {
		body["pooled"] = true // the old version does not know it
	}
	var out credentialEnvelope
	if err := b.env.Panel.PostLong("/api/databases/new-app", body, &out); err != nil {
		return dbLogins{}, err
	}
	return dbLogins{db, b.remember(out.Secrets[db+"_app"], db+"_app"), b.remember(out.Secrets[db+"_readonly"], db+"_readonly")}, nil
}

func (b *dbBox) panelRotate(login string) string {
	b.t.Helper()
	var out credentialEnvelope
	require.NoError(b.t, b.env.Panel.PostLong("/api/roles/"+login+"/rotate", map[string]any{}, &out))
	return b.remember(out.Secrets[login], login)
}

func (b *dbBox) panelDrop(path, name string) {
	b.t.Helper()
	resp, err := b.env.Panel.Do(http.MethodDelete, path+name, map[string]string{"confirm": name})
	require.NoError(b.t, err)
	require.NoError(b.t, resp.Err(), "the panel must drop %s", name)
}

// panelDropDatabase deletes a database with everything the panel offers to
// delete with it, and returns the logins that went.
func (b *dbBox) panelDropDatabase(name string) []string {
	b.t.Helper()
	var plan struct {
		OID          uint32   `json:"oid"`
		DeleteLogins []string `json:"delete_logins"`
	}
	require.NoError(b.t, b.env.Panel.GET("/api/databases/"+name+"/deletion", &plan))
	resp, err := b.env.Panel.Do(http.MethodDelete, "/api/databases/"+name, map[string]any{"confirm": name, "oid": plan.OID, "delete_logins": plan.DeleteLogins})
	require.NoError(b.t, err)
	require.NoError(b.t, resp.Err(), "the panel must drop %s", name)
	require.Equal(b.t, "0", b.scalar("postgres", "SELECT count(*) FROM pg_roles WHERE rolname LIKE '"+name+"%'"))
	return plan.DeleteLogins
}

// enablePoolerOld uses the Pooler page of v0.20.0. That version takes a PgBouncer
// that is still reading its files again (systemd: "reloading") for one that is down,
// and undoes what it did. Then the page is used once more, as its user would. The
// panel under test has no such excuse: see enablePooler.
func (b *dbBox) enablePoolerOld(logins, databases []string) {
	b.t.Helper()
	for try := 1; ; try++ {
		err := b.env.Panel.PostLong("/api/pooler/enable",
			map[string]any{"roles": logins, "databases": databases, "profile": "mixed"}, nil)
		if err == nil {
			return
		}
		require.ErrorContains(b.t, err, "automatically rolled back")
		require.Less(b.t, try, 5, "%v", err)
		b.t.Logf("the old panel undid the activation, try %d", try)
	}
}

func (b *dbBox) enablePooler(logins, databases []string) {
	b.t.Helper()
	require.NoError(b.t, b.env.Panel.PostLong("/api/pooler/enable",
		map[string]any{"roles": logins, "databases": databases, "profile": "mixed"}, nil))
}

func (b *dbBox) panelDatabases() (out []string) {
	b.t.Helper()
	var databases []struct{ Name, Owner string }
	require.NoError(b.t, b.env.Panel.GET("/api/databases", &databases))
	for _, d := range databases {
		out = append(out, d.Name+" owned by "+d.Owner)
	}
	return out
}

func (b *dbBox) panelRoles() (out []string) {
	b.t.Helper()
	var roles []struct {
		Name     string
		CanLogin bool `json:"can_login"`
	}
	require.NoError(b.t, b.env.Panel.GET("/api/roles", &roles))
	for _, r := range roles {
		if r.CanLogin {
			r.Name += " login"
		}
		out = append(out, r.Name)
	}
	return out
}

// panelTotal is the number of rows the panel's Data page shows for a table.
func (b *dbBox) panelTotal(db, schema, table string) int64 {
	b.t.Helper()
	page, err := b.env.Panel.TableRows(db, schema, table)
	require.NoError(b.t, err)
	require.Equal(b.t, "exact", page.TotalKind)
	return int64(page.Total)
}

type auditRow struct{ Actor, Action, Target, Result string }

// audit returns the panel's audit log, newest first.
func (b *dbBox) audit() []auditRow {
	b.t.Helper()
	var out struct{ Entries []auditRow }
	require.NoError(b.t, b.env.Panel.GET("/api/audit?limit=500", &out))
	return out.Entries
}

func (b *dbBox) requireAudit(actor, action, target, result string) {
	b.t.Helper()
	require.Equal(b.t, auditRow{actor, action, target, result}, b.audit()[0])
}

func (b *dbBox) requireBackup(kind string) {
	b.t.Helper()
	run, err := b.env.Panel.RunBackup(kind)
	require.NoError(b.t, err)
	done, err := b.env.Panel.AwaitBackup(run.ID, 15*time.Minute)
	require.NoError(b.t, err)
	require.Equal(b.t, "success", done.Result, "%s backup: %s", kind, done.Error)
}

// --- update and rollback -------------------------------------------------------

// installOld puts the released binary in place, as an admin would.
func (b *dbBox) installOld(version string) {
	b.t.Helper()
	path := os.Getenv("E2E_OLD_BINARY")
	argv := []string{"sh", "-c", "cat > /root/indiepg-old && install -m 0755 /root/indiepg-old /usr/local/bin/indiepg"}
	if path == "" {
		path = filepath.Join("..", "..", "scripts", "install.sh")
		argv = []string{"env", "INDIEPG_VERSION=" + version, "INDIEPG_NO_INSTALL=1", "sh"}
	}
	file, err := os.Open(path)
	require.NoError(b.t, err)
	defer func() { _ = file.Close() }()
	cmd := b.command(argv...)
	cmd.Stdin = file
	out, err := cmd.CombinedOutput()
	require.NoError(b.t, err, string(out))
	if os.Getenv("E2E_OLD_BINARY") == "" {
		require.Contains(b.t, string(out), "checksum verified")
		require.Contains(b.t, b.sh("cp /usr/local/bin/indiepg /root/indiepg-old; indiepg version"), version)
	}
	b.sh("! cmp -s /root/indiepg-old /root/indiepg-new")
}

// awaitPanel waits until the panel serves and has finished what it does in the
// background after a start: see to its read access and to the backup settings.
func (b *dbBox) awaitPanel() {
	b.t.Helper()
	b.env.AwaitReady(90 * time.Second)
	b.env.AwaitBackupSelfHeal()
	harness.Await(b.t, 3*time.Minute, time.Second, "the panel's startup work", func() (bool, error) {
		_, _, exit := b.exec("", "bash", "-c", `
			journalctl --no-pager -o cat _SYSTEMD_INVOCATION_ID="$(systemctl show --value -p InvocationID indiepg)" |
				grep -q "ensured panel read access" || exit 1
			log=/var/log/pgbackrest/main-stanza-create.log
			[ $log -nt /proc/$(systemctl show --value -p MainPID indiepg) ] || exit 1
			! pgrep -x pgbackrest`)
		return exit == 0, nil
	})
	require.NoError(b.t, b.env.Panel.Login(harness.AdminPassword))
}

// changesNothing proves that the commands f runs leave the server as it was.
func (b *dbBox) changesNothing(f func()) {
	b.t.Helper()
	before := b.record()
	f()
	require.Equal(b.t, before, b.record(), "nothing may change")
}

// record describes everything outside the panel's data that a command or an
// update could change by mistake: files, settings, roles, grants, processes, and
// the schema (not the content) of the panel's own database.
func (b *dbBox) record() map[string]string {
	b.t.Helper()
	r := map[string]string{
		"processes": b.readVitals(),
		"files": b.sh(`find /etc/postgresql /etc/postgresql-common /etc/pgbouncer /etc/pgbackrest* /etc/systemd/system \
			/var/lib/postgresql/*/main/postgresql.auto.conf -type f 2>/dev/null | sort |
			while read -r f; do stat -c '%n %U:%G %a' "$f"; sha256sum < "$f"; done`),
		"credentials files": b.sh("ls -l /root"),
		"panel schema":      b.panelSchema("true"),
	}
	for what, query := range map[string]string{
		"settings":    "SELECT name || '=' || setting FROM pg_settings WHERE source IN ('configuration file', 'command line', 'environment variable') ORDER BY 1",
		"roles":       "SELECT to_jsonb(r)::text FROM pg_authid r ORDER BY rolname",
		"memberships": "SELECT concat_ws(' ', roleid::regrole, member::regrole, grantor::regrole, admin_option, inherit_option, set_option) FROM pg_auth_members ORDER BY 1",
		"role config": "SELECT to_jsonb(s)::text FROM pg_db_role_setting s ORDER BY 1",
		"comments":    "SELECT to_jsonb(d)::text FROM pg_shdescription d ORDER BY 1",
		"databases":   "SELECT (to_jsonb(d) - 'datfrozenxid' - 'datminmxid')::text FROM pg_database d ORDER BY datname",
	} {
		r[what] = b.lines("postgres", query)
	}
	for _, db := range strings.Fields(b.lines("postgres", "SELECT datname FROM pg_database WHERE datallowconn AND datconnlimit <> -2")) {
		r["grants in "+db] = b.lines(db, `
			SELECT 'default ' || concat_ws(' ', defaclrole::regrole, defaclnamespace::regnamespace, defaclobjtype, defaclacl) FROM pg_default_acl
			UNION ALL SELECT 'schema ' || concat_ws(' ', nspname, nspowner::regrole, nspacl) FROM pg_namespace WHERE nspname !~ '^pg_(toast|temp)'
			UNION ALL SELECT 'relation ' || concat_ws(' ', oid::regclass, relowner::regrole, relacl) FROM pg_class WHERE relkind IN ('r', 'v', 'm', 'S', 'p', 'f')
			UNION ALL SELECT 'function ' || concat_ws(' ', oid::regprocedure, proowner::regrole, proacl) FROM pg_proc WHERE proacl IS NOT NULL
			UNION ALL SELECT 'extension ' || concat_ws(' ', extname, extversion) FROM pg_extension
			ORDER BY 1`)
	}
	return r
}

// lines returns the rows of a query with one column.
func (b *dbBox) lines(db, query string) string {
	b.t.Helper()
	return b.scalar(db, "SELECT string_agg(line, E'\\n') FROM ("+query+") AS q(line)")
}

// panelSchema is the schema of the panel's own database, as far as where allows it.
func (b *dbBox) panelSchema(where string) string {
	b.t.Helper()
	return b.scalarState("SELECT group_concat(type || ' ' || name || ' ' || coalesce(sql, ''), char(10)) FROM (SELECT * FROM sqlite_master WHERE " + where + " ORDER BY name)")
}

// scalarState queries a copy of the panel's own database.
func (b *dbBox) scalarState(query string) string {
	b.t.Helper()
	var out string
	// The panel may be writing while the two files are copied, so try again.
	require.NoError(b.t, harness.Poll(20*time.Second, 200*time.Millisecond, func() (bool, error) {
		dir := b.t.TempDir()
		for _, name := range []string{"indiepg.db", "indiepg.db-wal"} {
			raw, errs, exit := b.exec("", "cat", dbStateDir+"/"+name)
			if exit != 0 && name == "indiepg.db" {
				return false, errors.New(errs)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o600); err != nil {
				return false, err
			}
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "indiepg.db"))
		if err != nil {
			return false, err
		}
		defer func() { _ = db.Close() }()
		err = db.QueryRow(query).Scan(&out)
		return err == nil, err
	}))
	return out
}
