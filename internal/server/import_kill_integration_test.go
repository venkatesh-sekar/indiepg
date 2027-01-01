//go:build integration

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// These tests stop the whole panel in the middle of an import, start it again on the same
// state database and look at what it then does and says. The target is reached over its
// socket, like the panel's own server; the test runs as the postgres user of a container.

// writes matches the commands of an import that can change the target.
var writes = regexp.MustCompile(`(?i)\b(CREATE|ALTER|GRANT|REVOKE|DROP|COMMENT|REASSIGN)\b|globals|pg_restore`)

var drops = regexp.MustCompile(`DROP DATABASE IF EXISTS "(\w+)"`)

// cutDrop leaves a database as PostgreSQL does when its DROP DATABASE is interrupted:
// marked invalid. Nobody can connect to it, and only another DROP DATABASE helps.
func cutDrop(text string) error {
	c, err := tryConnect("postgres", "postgres")
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	_, err = c.Exec(context.Background(), `UPDATE pg_database SET datconnlimit = -2 WHERE datname = $1`, drops.FindStringSubmatch(text)[1])
	return err
}

// holdDrop makes the next CREATE or DROP DATABASE wait, as it does for a checkpoint on a
// slow disk, and calls waiting once it does. The lock is held by PostgreSQL itself for two
// seconds. So the command is still under way when the panel has been killed and starts again.
func holdDrop(waiting func()) error {
	holder, err := tryConnect("postgres", "postgres")
	if err != nil {
		return err
	}
	look, err := tryConnect("postgres", "postgres")
	if err != nil {
		return err
	}
	go func() {
		_, _ = holder.PgConn().Exec(context.Background(), `BEGIN; LOCK TABLE pg_catalog.pg_database IN SHARE MODE; SELECT pg_sleep(2)`).ReadAll()
	}()
	until := func(granted bool) error {
		for range 1000 {
			var ok bool
			if err := look.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'pg_catalog.pg_database'::regclass
				AND granted = $1 AND mode = CASE WHEN $1 THEN 'ShareLock' ELSE 'RowExclusiveLock' END)`, granted).Scan(&ok); err != nil || ok {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		return core.InternalError("nothing waits for pg_database")
	}
	if err := until(true); err != nil {
		return err
	}
	go func() {
		if until(false) == nil {
			waiting()
		}
	}()
	return nil
}

// stepRunner runs commands like the panel does and notes those that may change the
// target. After number `at` it calls reached, or while that command still runs if mid.
type stepRunner struct {
	mu      sync.Mutex
	real    exec.Runner
	log     []string
	at      int
	mid     bool
	reached func()
	// before sees every command first; with an error the command doesn't run. after sees
	// the end of it, and with an error its answer is lost.
	before, after func(text string) error
}

func (r *stepRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if spec.AsUser == "postgres" {
		spec.AsUser = "" // the test is that user already
	}
	text := spec.Name + " " + strings.Join(spec.Args, " ") + " " + spec.Stdin
	r.mu.Lock()
	n := 0
	if writes.MatchString(text) && !strings.Contains(text, "--list") {
		r.log = append(r.log, text)
		n = len(r.log)
	}
	r.mu.Unlock()
	if n != 0 && n == r.at && r.mid && !drops.MatchString(text) {
		time.AfterFunc(15*time.Millisecond, r.reached)
	}
	if r.before != nil {
		if err := r.before(text); err != nil {
			return exec.RunResult{ExitCode: 2}, err
		}
	}
	res, err := r.real.Run(ctx, spec)
	if n != 0 && n == r.at { // also with mid: a fast command must not let the panel go on
		r.reached()
	}
	if err == nil && r.after != nil {
		if err := r.after(text); err != nil {
			return exec.RunResult{ExitCode: 2}, err
		}
	}
	return res, err
}

func (r *stepRunner) DryRun() bool { return false }

// panel is one run of the panel on a state database.
type panel struct {
	*Server
	st    *store.Store
	token string
	steps *stepRunner
	last  []byte
}

func startPanel(t *testing.T, dir string) *panel {
	t.Helper()
	return startAgain(t, dir, false)
}

// startAgain starts the panel; with down PostgreSQL doesn't answer it.
func startAgain(t *testing.T, dir string, down bool) *panel {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	require.NoError(t, err)
	authn := auth.New(st, auth.DefaultLockoutPolicy(), defaultSessionTTL)
	require.NoError(t, authn.SetPassword(ctx, testPassword))
	cfg := config.Default()
	cfg.PGSocketDir = "/var/run/postgresql"
	log := core.Discard()
	steps := &stepRunner{real: exec.NewOSRunner(log, false)}
	if down {
		steps.before = func(string) error { return core.ExecError("PostgreSQL is away") }
	}
	srv, err := newServerWithRunner(steps, cfg, st, log, authn, testDist(), defaultSessionTTL)
	require.NoError(t, err)
	srv.lockPath = oplock.Path(filepath.Join(dir, "state.db"))
	srv.migrateWorkBase = filepath.Join(dir, "work")
	srv.startupRecover()
	if !down {
		settle(t, srv)
	}
	return &panel{Server: srv, st: st, token: login(t, srv, testPassword), steps: steps}
}

// settle is what the panel does in the background once it serves.
func settle(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	err := srv.settleStoppedImports(ctx)
	if err != nil { // a drop that outlived the panel came first; the panel looks again after 30 seconds
		t.Logf("SETTLE AGAIN: %v", err)
		time.Sleep(3 * time.Second)
		err = srv.settleStoppedImports(ctx)
	}
	require.NoError(t, err)
	target, err := srv.localTargetConn(ctx)
	require.NoError(t, err)
	require.NoError(t, srv.migrateEngine.CleanupRestores(ctx, target))
}

func (p *panel) call(t *testing.T, method, path string, body, into any) int {
	t.Helper()
	rec := authedRequest(t, p.Server, method, "/api"+path, p.token, body)
	p.last = rec.Body.Bytes()
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(p.last, &env), "%s", p.last)
	if into != nil && len(env.Data) > 0 {
		require.NoError(t, json.Unmarshal(env.Data, into))
	}
	return rec.Code
}

// run starts an import and waits for its end.
func (p *panel) run(t *testing.T, path string, body map[string]any) migrationResponse {
	t.Helper()
	var started migrateStartedResponse
	code := p.call(t, http.MethodPost, path, body, &started)
	require.Equal(t, http.StatusAccepted, code, "%s", p.last)
	var m migrationResponse
	require.Eventually(t, func() bool {
		p.call(t, http.MethodGet, "/migrate/"+strconv.FormatInt(started.ID, 10), nil, &m)
		return m.Status == "completed" || m.Status == "failed"
	}, 2*time.Minute, 20*time.Millisecond)
	require.Eventually(t, func() bool { return !p.migrationImportInFlight() }, 10*time.Second, 5*time.Millisecond)
	return m
}

func (p *panel) leftoverList(t *testing.T) []leftoverResponse {
	t.Helper()
	var out struct {
		Leftovers []leftoverResponse `json:"leftovers"`
	}
	require.Equal(t, http.StatusOK, p.call(t, http.MethodGet, "/migrate/leftovers", nil, &out))
	return out.Leftovers
}

// removeLeft deletes what a stopped import left, like the button in the panel does.
func (p *panel) removeLeft(t *testing.T, db string) {
	t.Helper()
	for _, l := range p.leftoverList(t) {
		if l.Database == db {
			code := p.call(t, http.MethodPost, "/migrate/leftovers/remove", map[string]any{"oid": l.OID, "confirm": db}, nil)
			require.Equal(t, http.StatusOK, code, "%s", p.last)
			return
		}
	}
	t.Fatalf("%s can't be removed in the panel", db)
}

// killEnv reaches the two servers.
type killEnv struct {
	host, port, pw string
	src, tgt       *pgx.Conn
}

func pgxTo(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func (e killEnv) srcDB(t *testing.T, db string) *pgx.Conn {
	return pgxTo(t, fmt.Sprintf("host=%s port=%s user=postgres password=%s dbname=%s sslmode=disable", e.host, e.port, e.pw, db))
}

func tgtDB(t *testing.T, user, db string) *pgx.Conn {
	t.Helper()
	c, err := tryConnect(user, db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func tryConnect(user, db string) (*pgx.Conn, error) {
	return pgx.Connect(context.Background(), fmt.Sprintf("host=/var/run/postgresql user=%s dbname=%s", user, db))
}

// sourceEnv says where the source is. The variable for its host is set only where this
// test runs in the network of the target: a host network could lead to someone else's server.
func sourceEnv() killEnv {
	return killEnv{host: os.Getenv("INDIEPG_TEST_MIGRATE_SRC_HOST"), port: os.Getenv("INDIEPG_TEST_MIGRATE_SRC_PORT"), pw: os.Getenv("INDIEPG_TEST_MIGRATE_PASSWORD")}
}

func newKillEnv(t *testing.T) killEnv {
	e := sourceEnv()
	if e.host == "" || e.port == "" {
		t.Skip("needs the source server and the network and socket of the target (scripts/test-integration.sh, stage imports)")
	}
	e.tgt = tgtDB(t, "postgres", "postgres")
	requireSameNetwork(t, e.tgt)
	e.src = e.srcDB(t, "postgres")
	return e
}

// requireSameNetwork stops a test whose 127.0.0.1 isn't the server behind the socket. An
// import logs in there, and in another network that could be somebody else's Postgres.
func requireSameNetwork(t *testing.T, c *pgx.Conn) {
	t.Helper()
	sqlAll(t, c, "CREATE TEMP TABLE network (id text)", "COPY network FROM PROGRAM 'readlink /proc/self/ns/net'")
	own, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.Equal(t, own, one[string](t, c, "SELECT id FROM network"), "run this in the network of the target (scripts/test-integration.sh)")
	require.Equal(t, "5432", one[string](t, c, "SHOW port"))
	sqlAll(t, c, "DROP TABLE network")
}

func sqlAll(t *testing.T, c *pgx.Conn, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		_, err := c.Exec(context.Background(), s)
		require.NoError(t, err, s)
	}
}

func one[T any](t *testing.T, c *pgx.Conn, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, c.QueryRow(context.Background(), sql, args...).Scan(&v), sql)
	return v
}

const databasesNow = `SELECT coalesce(string_agg(datname, ' ' ORDER BY datname), '') FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres'`

// reset gives both servers the state every case starts from.
func (e killEnv) reset(t *testing.T, kind killKind) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []*pgx.Conn{e.src, e.tgt} {
		rows, err := c.Query(ctx, `SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres'`)
		require.NoError(t, err)
		dbs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		if c == e.src && slices.Equal(dbs, []string{"kill_a", "kill_b"}) {
			continue
		}
		for _, db := range dbs {
			sqlAll(t, c, "DROP DATABASE "+core.QuoteIdent(db)+" WITH (FORCE)")
		}
		rows, err = c.Query(ctx, `SELECT rolname FROM pg_roles WHERE rolname !~ '^pg_' AND rolname <> 'postgres' ORDER BY rolname ~ '^indiepg_(admin|readonly)$'`)
		require.NoError(t, err)
		roles, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		for _, r := range roles {
			sqlAll(t, c, "DROP OWNED BY "+core.QuoteIdent(r), "DROP ROLE "+core.QuoteIdent(r))
		}
		if c != e.src {
			continue
		}
		sqlAll(t, c, `CREATE ROLE kill_owner LOGIN PASSWORD 'ownerpw'`, `CREATE ROLE kill_reader LOGIN PASSWORD 'readerpw'`,
			`CREATE ROLE kill_group NOLOGIN`, `GRANT kill_group TO kill_reader`, `COMMENT ON ROLE kill_owner IS 'owns the shop'`)
		for _, db := range []string{"kill_a", "kill_b"} {
			sqlAll(t, c, "CREATE DATABASE "+db+" OWNER kill_owner")
			d := e.srcDB(t, db)
			sqlAll(t, d, `SET ROLE kill_owner`, `CREATE TABLE public.items (id int PRIMARY KEY, body text)`,
				`INSERT INTO public.items SELECT n, repeat('x', 200) FROM generate_series(1, 20000) n`, `GRANT SELECT ON public.items TO kill_group`,
				`CREATE MATERIALIZED VIEW public.totals AS SELECT count(*)::int AS n FROM public.items`, `RESET ROLE`)
			require.NoError(t, d.Close(ctx))
		}
	}
	if kind.existing || kind.empty {
		sqlAll(t, e.tgt, `CREATE ROLE kill_app LOGIN`, `CREATE DATABASE kill_a OWNER kill_app`)
	}
	if kind.inPlace {
		d := tgtDB(t, "kill_app", "kill_a")
		sqlAll(t, d, `CREATE SCHEMA notes`)
		require.NoError(t, d.Close(ctx))
	}
	if kind.existing {
		d := tgtDB(t, "kill_app", "kill_a")
		sqlAll(t, d, `CREATE TABLE public.items (id int)`, `INSERT INTO public.items SELECT generate_series(1, 42)`)
		require.NoError(t, d.Close(ctx))
	}
}

// killKind is one way to import.
type killKind struct {
	name string
	path string
	// server is true for an import of the whole server.
	server bool
	// existing is true when kill_a is on the target already, with 42 rows, and gets replaced.
	existing bool
	// empty is true when kill_a is on the target already, without a table in it.
	empty bool
	// inPlace is true when that database was changed, so that it is filled in place.
	inPlace bool
	trusted bool
}

func (k killKind) body(e killEnv) map[string]any {
	src := map[string]any{"host": e.host, "port": e.port, "user": "postgres", "password": e.pw, "sslmode": "disable"}
	b := map[string]any{"source": src, "overwrite": k.existing, "trusted_source": k.trusted}
	if k.server {
		b["confirm"] = clusterOverwriteConfirm
	} else {
		src["database"] = "kill_a"
		b["target_database"], b["confirm"] = "kill_a", "kill_a"
	}
	return b
}

var killKinds = []killKind{
	{name: "server", path: "/migrate/cluster", server: true},
	{name: "single", path: "/migrate/single-db"},
	{name: "replace", path: "/migrate/single-db", existing: true},
	{name: "empty", path: "/migrate/single-db", empty: true},
	{name: "in place", path: "/migrate/single-db", empty: true, inPlace: true},
	{name: "trusted", path: "/migrate/single-db", trusted: true},
	{name: "trusted empty", path: "/migrate/single-db", empty: true, trusted: true},
	{name: "trusted replace", path: "/migrate/single-db", existing: true, trusted: true},
	{name: "trusted server replace", path: "/migrate/cluster", server: true, existing: true, trusted: true},
}

func dataHere(t *testing.T, db string) int {
	t.Helper()
	c := tgtDB(t, "postgres", db)
	defer c.Close(context.Background())
	if !one[bool](t, c, `SELECT to_regclass('public.items') IS NOT NULL`) {
		return -1
	}
	return one[int](t, c, `SELECT count(*)::int FROM public.items`)
}

// TestKilledImportIntegration stops the panel after every command of an import that can
// change this server starts it again and imports once more.
func TestKilledImportIntegration(t *testing.T) {
	if dir := os.Getenv("INDIEPG_TEST_KILL_DIR"); dir != "" {
		killChild(t, dir)
		return
	}
	e := newKillEnv(t)
	for _, kind := range killKinds {
		t.Run(kind.name, func(t *testing.T) {
			// One run to the end says which commands there are.
			e.reset(t, kind)
			p := startPanel(t, t.TempDir())
			require.NoError(t, p.pg.HardenPanelRoles(context.Background(), nil))
			p.steps.log = nil
			m := p.run(t, kind.path, kind.body(e))
			require.Equal(t, "completed", m.Status, m.Error)
			e.requireImported(t, kind, p)
			steps := slices.Clone(p.steps.log)
			for i, s := range steps {
				t.Logf("command %d: %.1500s", i+1, strings.Join(strings.Fields(s), " "))
			}
			for n := 1; n <= len(steps); n++ {
				// mid is killed while the command runs; late, when PostgreSQL ends a CREATE DATABASE
				// only after the panel is back; cut, when PostgreSQL stopped too, in the middle of
				// DROP DATABASE.
				for _, mid := range []string{"true", "late", "cut", "false"} {
					drop, create := drops.MatchString(steps[n-1]), strings.Contains(steps[n-1], "CREATE DATABASE")
					long := drop || create || strings.HasPrefix(steps[n-1], "pg_restore -d")
					if mid == "true" && !long || mid == "late" && !create || mid == "cut" && !drop {
						continue
					}
					t.Run(fmt.Sprintf("%d mid=%s", n, mid), func(t *testing.T) { e.killAt(t, kind, n, mid, steps[n-1]) })
				}
			}
		})
	}
}

// killChild is the panel that gets killed.
func killChild(t *testing.T, dir string) {
	kind := killKinds[slices.IndexFunc(killKinds, func(k killKind) bool { return k.name == os.Getenv("INDIEPG_TEST_KILL_KIND") })]
	p := startPanel(t, dir)
	at, err := strconv.Atoi(os.Getenv("INDIEPG_TEST_KILL_AT"))
	require.NoError(t, err)
	p.steps.mu.Lock()
	p.steps.log, p.steps.at, p.steps.mid = nil, at, os.Getenv("INDIEPG_TEST_KILL_MID") == "true"
	p.steps.reached = func() {
		_ = os.WriteFile(filepath.Join(dir, "reached"), nil, 0o600)
		select {}
	}
	if mid := os.Getenv("INDIEPG_TEST_KILL_MID"); mid != "false" {
		p.steps.before = func(text string) error {
			p.steps.mu.Lock()
			here := len(p.steps.log) == at && (mid == "late" || drops.MatchString(text))
			p.steps.mu.Unlock()
			if !here {
				return nil
			}
			if mid != "cut" {
				return holdDrop(p.steps.reached)
			}
			if err := cutDrop(text); err != nil {
				return err
			}
			p.steps.reached()
			return nil
		}
	}
	p.steps.mu.Unlock()
	m := p.run(t, kind.path, kind.body(sourceEnv()))
	if m.Status == "completed" { // the panel's next look drops an empty original
		require.NoError(t, os.WriteFile(filepath.Join(dir, "imported"), nil, 0o600))
		settle(t, p.Server)
	}
	t.Fatalf("the import ended before it was killed: %s %s", m.Status, m.Error)
}

// killSession kills every process of a session, like a stopped service or container.
func killSession(sid int) {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, f := range stats {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s := string(b)
		fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(fields) > 3 && fields[3] == strconv.Itoa(sid) {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(f)))
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// killAt is one cell of the table.
func (e killEnv) killAt(t *testing.T, kind killKind, n int, mid, command string) {
	e.reset(t, kind)
	dir := t.TempDir()
	p := startPanel(t, dir)
	require.NoError(t, p.pg.HardenPanelRoles(context.Background(), nil))
	require.NoError(t, p.st.Close())
	before := one[string](t, e.tgt, databasesNow)

	child := osexec.Command(os.Args[0], "-test.run", "^TestKilledImportIntegration$")
	child.Env = append(os.Environ(), "INDIEPG_TEST_KILL_DIR="+dir, "INDIEPG_TEST_KILL_KIND="+kind.name, "INDIEPG_TEST_KILL_AT="+strconv.Itoa(n), "INDIEPG_TEST_KILL_MID="+mid)
	out, err := os.Create(filepath.Join(dir, "out"))
	require.NoError(t, err)
	child.Stdout, child.Stderr = out, out
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, child.Start())
	ended := make(chan struct{})
	go func() { _ = child.Wait(); close(ended) }()
	reached := func() bool { _, err := os.Stat(filepath.Join(dir, "reached")); return err == nil }
	require.Eventually(t, func() bool {
		select {
		case <-ended:
			return true
		default:
			return reached()
		}
	}, time.Minute, 5*time.Millisecond)
	killSession(child.Process.Pid)
	<-ended
	if !reached() {
		b, _ := os.ReadFile(filepath.Join(dir, "out"))
		t.Fatalf("the panel was not killed where it should be: %s", b)
	}
	killed := one[string](t, e.tgt, databasesNow)

	// The panel starts again.
	p = startPanel(t, dir)
	defer p.st.Close()
	if mid == "late" {
		for one[bool](t, e.tgt, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE state = 'active' AND query LIKE 'CREATE DATABASE%')`) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	var all struct {
		Migrations []migrationResponse `json:"migrations"`
	}
	require.Equal(t, http.StatusOK, p.call(t, http.MethodGet, "/migrate", nil, &all))
	require.Len(t, all.Migrations, 1)
	m, left := all.Migrations[0], p.leftoverList(t)
	if _, err := os.Stat(filepath.Join(dir, "imported")); err == nil {
		require.Equal(t, "completed", m.Status)
		require.Equal(t, "kill_a", one[string](t, e.tgt, databasesNow))
		require.Equal(t, 20000, dataHere(t, "kill_a"))
	} else {
		require.Equal(t, "failed", m.Status)
	}
	said := m.Error + "\n" + strings.Join(m.Notes, "\n")
	now := one[string](t, e.tgt, databasesNow)
	t.Logf("KILLED %s | after %d mid=%s %.90s\n  databases when killed: %s\n  databases after the start: %s\n  the panel says: %s\n  unfinished copies: %+v",
		kind.name, n, mid, strings.Join(strings.Fields(command), " "), killed, now, strings.ReplaceAll(said, "\n", " / "), left)

	if _, finished, found := strings.Cut(m.Error, "Finished and open to their logins: "); found {
		finished, _, _ = strings.Cut(finished, ". ")
		for _, name := range strings.Split(finished, ", ") {
			require.Contains(t, strings.Fields(now), strings.Trim(name, `"`), "said to be a finished database")
		}
	}

	// Every database is either as before, or listed as unfinished, or named in the record.
	for _, db := range strings.Fields(now) {
		listed := slices.ContainsFunc(left, func(l leftoverResponse) bool { return l.Database == db })
		// An original that is set aside keeps the rights it had: they are read from it, and
		// it works right away for a person who renames it back.
		unfinished := slices.ContainsFunc(left, func(l leftoverResponse) bool { return l.Database == db && l.Kind == migrate.MadeDatabase })
		known := slices.Contains(strings.Fields(before), db)
		require.True(t, known || listed || strings.Contains(said, db), "nobody says what %s is", db)
		if unfinished {
			require.False(t, one[bool](t, e.tgt, `SELECT EXISTS (SELECT 1 FROM pg_roles r, pg_database d WHERE d.datname = $1
				AND d.datallowconn AND NOT r.rolsuper AND r.rolname !~ '^(indiepg|pg)_' AND has_database_privilege(r.oid, d.oid, 'CONNECT'))`, db), "logins get into the unfinished %s", db)
		}
	}
	if kind.empty {
		// The empty original is here, or the checked copy is, and the app gets in.
		require.Contains(t, strings.Fields(now), "kill_a")
		rows := dataHere(t, "kill_a")
		if kind.inPlace && rows >= 0 {
			require.Contains(t, said, "kill_a", "nobody says that the database is half filled")
		} else {
			require.Contains(t, []int{-1, 20000}, rows)
		}
		require.NoError(t, tgtDB(t, "kill_app", "kill_a").Close(context.Background()))
	}
	if kind.existing {
		// The original is here with its data, or the checked copy is, and the app gets in.
		require.Contains(t, strings.Fields(now), "kill_a")
		rows := dataHere(t, "kill_a")
		require.Contains(t, []int{42, 20000}, rows)
		if !kind.server || rows == 42 {
			app := tgtDB(t, "kill_app", "kill_a")
			require.Equal(t, rows, one[int](t, app, `SELECT count(*)::int FROM public.items`))
			require.NoError(t, app.Close(context.Background()))
		}
		if aside := migrate.ReplacedName("kill_a"); strings.Contains(now, aside) {
			sqlAll(t, e.tgt, "ALTER DATABASE "+aside+" ALLOW_CONNECTIONS true")
			require.Equal(t, 42, dataHere(t, aside))
			sqlAll(t, e.tgt, "ALTER DATABASE "+aside+" ALLOW_CONNECTIONS false")
			require.Contains(t, said, aside)
		}
	}

	// The same import again.
	again := p.run(t, kind.path, kind.body(e))
	t.Logf("REPEAT %s %s", again.Status, again.Error)
	for tries := 0; again.Status != "completed" && tries < 2; tries++ {
		again = e.asTold(t, p, kind, again)
	}
	require.Equal(t, "completed", again.Status, again.Error)
	e.requireImported(t, kind, p)
}

// asTold does what the refusal of a repeat tells the person to do.
func (e killEnv) asTold(t *testing.T, p *panel, kind killKind, m migrationResponse) migrationResponse {
	t.Helper()
	body := kind.body(e)
	if aside := migrate.ReplacedName("kill_a"); strings.Contains(m.Error, aside) {
		p.removeLeft(t, aside)
	}
	if kind.server && strings.Contains(m.Error, "nothing was changed: \"kill_") {
		body["exclude"] = []string{}
		for _, db := range []string{"kill_a", "kill_b"} {
			if strings.Contains(m.Error, `"`+db+`"`) {
				body["exclude"] = append(body["exclude"].([]string), db)
			}
		}
	}
	if strings.Contains(m.Error, "overwrite") || kind.empty && strings.Contains(m.Error, migrate.ReplacedName("kill_a")) {
		body["overwrite"], body["confirm"] = true, "kill_a"
	}
	m = p.run(t, kind.path, body)
	t.Logf("AS TOLD %s %s", m.Status, m.Error)
	return m
}

// requireTidied takes the panel's next look, at most 30 seconds later. Only two kinds of
// databases may wait for it, both shut: the empty one that an import replaced, and a copy
// whose CREATE DATABASE outlived the killed panel and ended after its first look.
func (e killEnv) requireTidied(t *testing.T, p *panel) {
	t.Helper()
	waiting := slices.DeleteFunc(strings.Fields(one[string](t, e.tgt, databasesNow)), func(db string) bool {
		return !strings.HasPrefix(db, "indiepg_import_")
	})
	if len(waiting) == 0 {
		return
	}
	made, err := p.st.ListImportObjects(t.Context())
	require.NoError(t, err)
	for _, db := range waiting {
		require.False(t, one[bool](t, e.tgt, `SELECT datallowconn FROM pg_database WHERE datname = $1`, db), "%s lets logins in", db)
		oid := one[int64](t, e.tgt, `SELECT oid::bigint FROM pg_database WHERE datname = $1`, db)
		i := slices.IndexFunc(made, func(o store.ImportObject) bool { return o.OID == oid || db == "indiepg_import_"+o.Token })
		require.GreaterOrEqual(t, i, 0, "%s isn't on record", db)
		if made[i].Kind != migrate.MadeEmpty {
			m, err := p.st.GetMigration(t.Context(), made[i].MigrationID)
			require.NoError(t, err)
			require.Equal(t, "failed", m.Status, "an import that was not stopped left %s", db)
		}
	}
	settle(t, p.Server)
}

// requireImported checks the end: the data is there, its logins get in, nothing is left
// over and nobody gained anything.
func (e killEnv) requireImported(t *testing.T, kind killKind, p *panel) {
	t.Helper()
	dbs, users := "kill_a", []string{}
	switch {
	case kind.server:
		dbs, users = "kill_a kill_b", []string{"kill_owner", "kill_reader"}
	case kind.existing, kind.empty:
		users = []string{"kill_app"}
	}
	e.requireTidied(t, p)
	require.Equal(t, dbs, one[string](t, e.tgt, databasesNow))
	for _, db := range strings.Fields(dbs) {
		require.Equal(t, 20000, dataHere(t, db))
		c := tgtDB(t, "postgres", db)
		require.Equal(t, 20000, one[int](t, c, `SELECT n FROM public.totals`))
		require.NoError(t, c.Close(context.Background()))
		for _, u := range users {
			c := tgtDB(t, u, db)
			require.Equal(t, 20000, one[int](t, c, `SELECT count(*)::int FROM public.items`))
			require.NoError(t, c.Close(context.Background()))
		}
		require.True(t, one[bool](t, e.tgt, `SELECT has_database_privilege('public', $1, 'CONNECT')`, db), "%s is closed", db)
	}
	if kind.server {
		require.Equal(t, "owns the shop", one[string](t, e.tgt, `SELECT shobj_description(oid, 'pg_authid') FROM pg_roles WHERE rolname = 'kill_owner'`))
		require.True(t, one[bool](t, e.tgt, `SELECT shobj_description(oid, 'pg_authid') IS NULL FROM pg_roles WHERE rolname = 'kill_group'`))
	}
	require.Empty(t, one[string](t, e.tgt, `SELECT coalesce(string_agg(rolname, ' '), '') FROM pg_roles WHERE rolname ~ '^indiepg_restore'`))
	require.Empty(t, p.leftoverList(t))
	made, err := p.st.ListImportObjects(context.Background())
	require.NoError(t, err)
	for _, o := range made {
		require.Zero(t, o.OID, "%s is still on the list", o.Name) // see migrate.Leftovers
	}
}
