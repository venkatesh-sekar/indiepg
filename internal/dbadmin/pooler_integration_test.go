//go:build integration

package dbadmin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// This runs the service against a real Postgres and a real PgBouncer. It changes
// the machine it runs on, so it only does so inside the container that
// testdata/pooler-integration.sh makes for it.

// racing is the cluster with something that happens at the worst moment: after
// Postgres took a change and before the pooler has it.
type racing struct {
	*pg.Manager
	between func()
}

func (r *racing) SetLoginPassword(ctx context.Context, login string, p dbmodel.Password) (bool, error) {
	changed, err := r.Manager.SetLoginPassword(ctx, login, p)
	if r.between != nil {
		r.between()
	}
	return changed, err
}

func (r *racing) SetConnectionLimit(ctx context.Context, database string, limit int) (bool, error) {
	changed, err := r.Manager.SetConnectionLimit(ctx, database, limit)
	if r.between != nil {
		r.between()
	}
	return changed, err
}

func (r *racing) DropPlanned(ctx context.Context, d dbmodel.Deletion, confirm string, end, logins []string) error {
	err := r.Manager.DropPlanned(ctx, d, confirm, end, logins)
	if r.between != nil {
		r.between()
	}
	return err
}

// childEnv makes the test binary carry out one operation and exit, so that a
// test can kill it the way it happens in real life.
const childEnv = "INDIEPG_TEST_CHILD_OPERATION"

func TestMain(m *testing.M) {
	if arg := os.Getenv(childEnv); arg != "" {
		if err := runInChild(arg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// operation is one command, in a form that another process can be given.
type operation struct {
	Name, Database, Login, Password string
	Between                         string // what the child does between Postgres and the pooler
	Dir                             string // of the state database and the lock
}

func (o operation) run(ctx context.Context, s *Service) (changed bool, steps []dbmodel.Step, err error) {
	on, limit := true, 40
	password := func(context.Context, dbmodel.State) (Credential, error) {
		return Credential{Password: dbmodel.Password(o.Password)}, nil
	}
	switch o.Name {
	case "create":
		env, err := s.Create(ctx, CreateRequest{Database: o.Database, Pool: true, Extensions: []string{"citext"}, ConnectionLimit: &limit,
			Passwords: func(context.Context, dbmodel.State) (AppCredentials, error) {
				return AppCredentials{AppPasswords: dbmodel.AppPasswords{App: dbmodel.Password(o.Password), Readonly: readPassword}}, nil
			}})
		return env.Changed, env.Steps, err
	case "update":
		env, err := s.Update(ctx, UpdateRequest{Database: o.Database, Pool: &on, ConnectionLimit: &limit, AddExtensions: []string{"citext"}})
		return env.Changed, env.Steps, err
	case "add-readonly":
		env, err := s.AddReadonly(ctx, ReadonlyRequest{Database: o.Database, Login: o.Login, Password: password})
		return env.Changed, env.Steps, err
	case "rotate":
		env, err := s.Rotate(ctx, RotateRequest{Login: o.Login, Confirm: o.Login, Password: password})
		return env.Changed, env.Steps, err
	case "delete":
		plan, err := s.PlanDelete(ctx, o.Database)
		if core.CodeOf(err) == core.CodeNotFound {
			return false, nil, nil // nothing is left
		} else if err != nil {
			return false, nil, err
		}
		env, err := s.Delete(ctx, DeleteRequest{Database: o.Database, Confirm: o.Database, OID: &plan.OID,
			EndConnections: []string{o.Database + "_app", o.Database + "_readonly"}, DeleteLogins: plan.DeleteLogins})
		return env.Changed, env.Steps, err
	}
	return false, nil, fmt.Errorf("unknown operation %q", o.Name)
}

func runInChild(arg string) error {
	var o operation
	if err := json.Unmarshal([]byte(arg), &o); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := newRealService(ctx, o.Dir)
	if err != nil {
		return err
	}
	defer r.close()
	r.cluster.between = func() {
		switch o.Between {
		case "wait":
			fmt.Println("between")
			<-ctx.Done()
		case "stop the pooler":
			_ = osexec.Command("pkill", "-STOP", "-x", "pgbouncer").Run()
			fmt.Println("between")
		}
	}
	fmt.Println("go")
	_, _, err = o.run(ctx, r.Service)
	return err
}

// realService is the service as the command line builds it.
type realService struct {
	*Service
	cluster *racing
	manager *pgbouncer.Manager
	state   *store.Store
	audit   *fakeStore
}

func newRealService(ctx context.Context, dir string) (*realService, error) {
	state, err := store.Open(dir + "/state.db")
	if err != nil {
		return nil, err
	}
	runner := exec.NewOSRunner(core.Discard(), false)
	r := &realService{state: state, audit: &fakeStore{}, manager: pgbouncer.New(pgbouncer.Options{Runner: runner}),
		cluster: &racing{Manager: pg.New(pg.Options{Runner: runner, Config: config.Default(), PGMajor: 17})}}
	r.Service = New(Options{Cluster: r.cluster, Pooler: NewPooler(r.manager, r.cluster, state), Store: r.audit, Actor: ActorCLI,
		LockPath: oplock.Path(dir + "/state.db")})
	return r, r.cluster.Connect(ctx)
}

func (r *realService) close() {
	r.cluster.Close()
	_ = r.state.Close()
}

// killed starts o in another process, kills that process once when returns, and
// says whether it was still at work.
func killed(t *testing.T, o operation, when func(said *bufio.Scanner)) bool {
	t.Helper()
	arg, err := json.Marshal(o)
	require.NoError(t, err)
	child, stderr := osexec.Command(os.Args[0]), &strings.Builder{}
	child.Env = append(os.Environ(), childEnv+"="+string(arg))
	child.Stderr = stderr
	out, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	defer func() { _ = child.Process.Kill() }()
	said := bufio.NewScanner(out)
	require.True(t, said.Scan(), "%s", stderr)
	when(said)
	_ = child.Process.Kill()
	_ = child.Wait()
	if child.ProcessState.Exited() {
		require.True(t, child.ProcessState.Success(), "the child failed by itself: %s", stderr)
	}
	return !child.ProcessState.Exited()
}

func sh(t *testing.T, script string) string {
	t.Helper()
	out, err := osexec.Command("sh", "-c", script).CombinedOutput()
	require.NoError(t, err, "%s: %s", script, out)
	return strings.TrimSpace(string(out))
}

func dial(database, user, password string) (*pgx.Conn, error) {
	return dialPort(6432, database, user, password)
}

func dialPort(port int, database, user, password string) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	config, err := pgx.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d dbname=%s user=%s password=%s sslmode=disable", port, database, user, password))
	if err != nil {
		return nil, err
	}
	config.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	return pgx.ConnectConfig(ctx, config)
}

// works logs in through the pooler and runs a query.
func works(database, user, password string) error {
	conn, err := dial(database, user, password)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = conn.Exec(ctx, "SELECT 1")
	return err
}

func TestPoolerIntegration(t *testing.T) {
	if os.Getenv("INDIEPG_POOLER_CONTAINER") == "" {
		t.Skip("runs in the container made by testdata/pooler-integration.sh")
	}
	t.Log(strings.SplitN(sh(t, "pgbouncer --version"), "\n", 2)[0])

	ctx, dir := context.Background(), t.TempDir()
	s, err := newRealService(ctx, dir)
	require.NoError(t, err)
	defer s.close()
	race, cluster := s.cluster, s.cluster.Manager

	passwords := func(app string) func(context.Context, dbmodel.State) (AppCredentials, error) {
		return func(context.Context, dbmodel.State) (AppCredentials, error) {
			return AppCredentials{AppPasswords: dbmodel.AppPasswords{App: dbmodel.Password(app), Readonly: readPassword}}, nil
		}
	}
	password := func(p string) func(context.Context, dbmodel.State) (Credential, error) {
		return func(context.Context, dbmodel.State) (Credential, error) {
			return Credential{Password: dbmodel.Password(p)}, nil
		}
	}
	create := func(name string, pool bool) Envelope[CreateData] {
		env, err := s.Create(ctx, CreateRequest{Database: name, Pool: pool, Passwords: passwords(appPassword)})
		require.NoError(t, err)
		return env
	}
	rotate := func(login, p string) (Envelope[RotateData], error) {
		return s.Rotate(ctx, RotateRequest{Login: login, Confirm: login, Password: password(p)})
	}
	pool := func(name string, on bool) (Envelope[UpdateData], error) {
		return s.Update(ctx, UpdateRequest{Database: name, Pool: &on, Confirm: name})
	}

	create("shop", false)
	_, err = s.manager.Enable(ctx, cluster, s.state, pgbouncer.EnableParams{RoleNames: []string{"shop_app", "shop_readonly"},
		Databases: []string{"shop"}, PGMaxConnections: 200, Profile: pg.ProfileMixed, ListenAddr: "127.0.0.1"})
	require.NoError(t, err)
	sh(t, ": > /var/log/systemctl.log")
	pid := sh(t, "pgrep -x pgbouncer")

	// A connection of another database, open through everything below.
	held, err := dial("shop", "shop_app", appPassword)
	require.NoError(t, err)
	defer held.Close(ctx)
	var backend int
	require.NoError(t, held.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&backend))
	_, err = held.Exec(ctx, "BEGIN")
	require.NoError(t, err)
	stillOpen := func(t *testing.T) {
		t.Helper()
		var now int
		require.NoError(t, held.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&now), "the open connection of another database broke")
		require.Equal(t, backend, now)
		require.Equal(t, pid, sh(t, "pgrep -x pgbouncer"), "the pooler was restarted")
	}

	t.Run("create pooled", func(t *testing.T) {
		env := create("myapp", true)
		require.True(t, env.Data.Database.Pooled)
		require.NoError(t, works("myapp", "myapp_app", appPassword))
		require.NoError(t, works("myapp", "myapp_readonly", readPassword))
		stillOpen(t)
		require.False(t, create("myapp", true).Changed, "a second run changes nothing")
		stillOpen(t)
	})

	t.Run("take out and put back", func(t *testing.T) {
		env, err := pool("myapp", false)
		require.NoError(t, err)
		require.True(t, env.Changed)
		require.Error(t, works("myapp", "myapp_app", appPassword))
		stillOpen(t)
		env, err = pool("myapp", true)
		require.NoError(t, err)
		require.True(t, env.Changed)
		require.NoError(t, works("myapp", "myapp_app", appPassword))
		stillOpen(t)
	})

	t.Run("rotate while an app reconnects", func(t *testing.T) {
		var refused error
		race.between = func() {
			// Without an open server connection the pooler tries the old password
			// at Postgres. After that it refuses everyone for server_login_retry.
			sh(t, `sudo -u postgres psql -qc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'myapp_app'"`)
			refused = works("myapp", "myapp_app", appPassword)
			// PgBouncer may hand out a connection that has just ended before it notices.
			for deadline := time.Now().Add(5 * time.Second); refused != nil && strings.Contains(refused.Error(), "57P01") && time.Now().Before(deadline); {
				refused = works("myapp", "myapp_app", appPassword)
			}
		}
		defer func() { race.between = nil }()
		start := time.Now()
		env, err := rotate("myapp_app", otherPassword)
		took := time.Since(start)
		require.ErrorContains(t, refused, "password authentication failed")
		require.NoError(t, err)
		require.Less(t, took, 10*time.Second, "server_login_retry is 15 seconds")
		require.True(t, env.Changed)
		require.NoError(t, works("myapp", "myapp_app", otherPassword), "right after the answer")
		require.Error(t, works("myapp", "myapp_app", appPassword))
		stillOpen(t)
		t.Logf("rotation took %s in all", took.Round(time.Millisecond))

		race.between = nil
		env, err = rotate("myapp_app", otherPassword)
		require.NoError(t, err)
		require.False(t, env.Changed)
	})

	t.Run("killed between Postgres and the pooler", func(t *testing.T) {
		_, err := cluster.SetLoginPassword(ctx, "myapp_app", "third-password-0123456789abcdef")
		require.NoError(t, err)
		require.Error(t, works("myapp", "myapp_app", "third-password-0123456789abcdef"))
		env, err := rotate("myapp_app", "third-password-0123456789abcdef")
		require.NoError(t, err)
		require.Equal(t, statusUnchanged, env.Steps[0].Status)
		require.Equal(t, statusDone, env.Steps[1].Status)
		require.NoError(t, works("myapp", "myapp_app", "third-password-0123456789abcdef"))
		stillOpen(t)
	})

	// Every operation is killed again and again, each time a little later, and
	// repeated at once.
	inPostgres := func(query string) string {
		return sh(t, `sudo -u postgres psql -v ON_ERROR_STOP=1 -tAXc "`+query+`"`)
	}
	passwordNo := func(n int) string { return fmt.Sprintf("password-number-%04d-0123456789", n) }
	deleted := func(t *testing.T, name string) {
		t.Helper()
		require.Equal(t, "0", inPostgres("SELECT count(*) FROM pg_database WHERE datname = '"+name+"'"))
		require.Equal(t, "0", inPostgres("SELECT count(*) FROM pg_roles WHERE starts_with(rolname, '"+name+"_')"))
		require.Empty(t, sh(t, "grep -hE '\\b"+name+"(_|\\b)' /etc/pgbouncer/pgbouncer.ini /etc/pgbouncer/userlist.txt || true"))
		stillOpen(t)
	}
	finish := func(t *testing.T, o operation) (first []string) {
		t.Helper()
		if o.Name == "delete" {
			_, steps, err := o.run(ctx, s.Service)
			require.NoError(t, err)
			for _, step := range steps {
				first = append(first, step.Name)
			}
			changed, _, err := o.run(ctx, s.Service)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, "0", inPostgres("SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'indiepg-run-%'"))
			deleted(t, o.Database)
			return first
		}
		_, steps, err := o.run(ctx, s.Service)
		require.NoError(t, err)
		for _, step := range steps {
			if step.Status == statusUnchanged {
				first = append(first, step.Name)
			}
		}
		changed, _, err := o.run(ctx, s.Service)
		require.NoError(t, err)
		require.False(t, changed, "nothing is missing after the second run")
		require.Equal(t, "0", inPostgres("SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'indiepg-run-%'"))
		ports := []int{5432, 6432}
		if o.Name == "add-readonly" {
			ports = ports[:1] // it says that the pooler does not know the login yet
		}
		for _, port := range ports {
			login := o.Login
			if login == "" {
				login = o.Database + "_app"
			}
			conn, err := dialPort(port, o.Database, login, o.Password)
			require.NoError(t, err, "port %d", port)
			require.NoError(t, conn.Close(ctx))
		}
		if o.Name == "create" || o.Name == "update" {
			require.Equal(t, "40", inPostgres("SELECT datconnlimit FROM pg_database WHERE datname = '"+o.Database+"'"))
			require.NoError(t, works(o.Database, o.Database+"_readonly", readPassword))
			_, err := pool(o.Database, false) // the others need the connections
			require.NoError(t, err)
		}
		stillOpen(t)
		return first
	}
	refused := func(t *testing.T, o operation, passwords ...string) {
		t.Helper()
		for _, p := range passwords {
			for _, port := range []int{5432, 6432} {
				_, err := dialPort(port, o.Database, o.Login, p)
				require.ErrorContains(t, err, "authentication failed", "port %d", port)
			}
		}
	}
	create("kept", true)
	// While shop was alone in the pooler, PgBouncer opened more connections for it
	// than it does now. They count as used until they have been idle for minutes.
	sh(t, `sudo -u postgres psql -qc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'shop_app' AND state = 'idle'"`)
	last := 0 // the number of the password that kept_app has
	_, err = rotate("kept_app", passwordNo(last))
	require.NoError(t, err)
	for name, later := range map[string]time.Duration{"create": 100 * time.Millisecond, "update": 100 * time.Millisecond,
		"add-readonly": 40 * time.Millisecond, "rotate": 40 * time.Millisecond, "delete": 40 * time.Millisecond} {
		t.Run("killed at any moment, then again: "+name, func(t *testing.T) {
			interrupted, over := 0, 0
			reached := map[string]int{}
			for n := 0; over < 2; n++ {
				require.Less(t, n, 200)
				o := operation{Name: name, Dir: dir, Database: "kept", Login: "kept_app", Password: appPassword}
				switch name {
				case "create":
					o.Database, o.Login = fmt.Sprintf("new%d", n), ""
				case "update":
					o.Database, o.Login = fmt.Sprintf("old%d", n), ""
					create(o.Database, false)
				case "add-readonly":
					o.Login = fmt.Sprintf("kept_reader%d", n)
				case "rotate":
					o.Password = passwordNo(last + 1)
				case "delete":
					o.Database, o.Login = fmt.Sprintf("bygone%d", n), ""
					create(o.Database, true)
				}
				if killed(t, o, func(*bufio.Scanner) { time.Sleep(time.Duration(n) * later) }) {
					interrupted, over = interrupted+1, 0
				} else {
					over++
				}
				if name == "rotate" {
					others := []string{passwordNo(last)}
					if last++; n%2 == 1 { // somebody chooses another one
						others = append(others, o.Password)
						last++
						o.Password = passwordNo(last)
					}
					reached[strings.Join(finish(t, o), ",")]++
					refused(t, o, others...)
					continue
				}
				reached[strings.Join(finish(t, o), ",")]++
			}
			require.Greater(t, interrupted, 3)
			what := "what the killed run had done"
			if name == "delete" {
				what = "what it had left to do"
			}
			t.Logf("killed %d times; %s: %v", interrupted, what, reached)
		})
	}

	fileChanged := func(path string) func(*bufio.Scanner) {
		before, err := os.Stat(path)
		require.NoError(t, err)
		return func(*bufio.Scanner) {
			for i := 0; i < 20000; i++ {
				if now, err := os.Stat(path); err == nil && !(os.SameFile(before, now) && now.ModTime().Equal(before.ModTime())) {
					return
				}
				time.Sleep(time.Millisecond)
			}
			require.Fail(t, "the file never changed")
		}
	}
	for i, name := range []string{"update", "rotate", "delete"} {
		for _, at := range []string{"between Postgres and the pooler", "while the pooler does not answer", "right after the file was written"} {
			t.Run("killed "+at+", then again: "+name, func(t *testing.T) {
				o := operation{Name: name, Dir: dir, Database: "kept", Login: "kept_app", Password: appPassword}
				file := "/etc/pgbouncer/userlist.txt"
				if name != "rotate" {
					o.Database, o.Login = fmt.Sprintf("late%d_%d", i, time.Now().UnixNano()), ""
					create(o.Database, name == "delete")
					file = "/etc/pgbouncer/pgbouncer.ini"
				} else {
					o.Password = passwordNo(last + 1)
				}
				when := func(said *bufio.Scanner) { require.True(t, said.Scan()) }
				switch at {
				case "between Postgres and the pooler":
					o.Between = "wait"
				case "while the pooler does not answer":
					o.Between = "stop the pooler"
					when = func(said *bufio.Scanner) { require.True(t, said.Scan()); time.Sleep(500 * time.Millisecond) }
				default:
					when = fileChanged(file)
				}
				require.True(t, killed(t, o, when))
				sh(t, "pkill -CONT -x pgbouncer")
				if name != "rotate" {
					finish(t, o)
					return
				}
				old, first := passwordNo(last), o.Password
				last += 2
				o.Password = passwordNo(last)
				finish(t, o)
				refused(t, o, old, first)
			})
		}
	}
	_, err = pool("kept", false)
	require.NoError(t, err)

	t.Run("delete while an app reconnects", func(t *testing.T) {
		create("leaving", true)
		stop, ended, served := make(chan struct{}), make(chan struct{}), atomic.Int64{}
		go func() {
			defer close(ended)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if conn, err := dialPort(6432, "leaving", "leaving_app", appPassword); err == nil {
					if _, err := conn.Exec(ctx, "SELECT 1"); err == nil {
						served.Add(1)
					}
					_ = conn.Close(ctx)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		defer func() { close(stop); <-ended }()
		require.Eventually(t, func() bool { return served.Load() > 5 }, 20*time.Second, 10*time.Millisecond)

		// Nobody agreed to end its connections: it notices nothing.
		plan, err := s.PlanDelete(ctx, "leaving")
		require.NoError(t, err)
		require.True(t, plan.Pooled)
		require.NotEmpty(t, plan.Connections)
		require.Equal(t, "leaving_app", plan.Connections[0].Login)
		r := DeleteRequest{Database: "leaving", Confirm: "leaving", OID: &plan.OID, DeleteLogins: plan.DeleteLogins}
		_, err = s.Delete(ctx, r)
		require.Equal(t, core.CodeConflict, core.CodeOf(err), "%v", err)
		before := served.Load()
		require.Eventually(t, func() bool { return served.Load() > before+5 }, 20*time.Second, 10*time.Millisecond)
		require.NoError(t, works("leaving", "leaving_app", appPassword))
		require.NoError(t, works("leaving", "leaving_readonly", readPassword))

		// The pooler does not answer once the database is gone: that is said, and the
		// next run does the rest.
		r.EndConnections = []string{"leaving_app", "leaving_readonly"}
		race.between = func() { sh(t, "pkill -STOP -x pgbouncer") }
		_, err = s.Delete(ctx, r)
		race.between = nil
		sh(t, "pkill -CONT -x pgbouncer")
		require.Equal(t, core.CodePartial, core.CodeOf(err), "%v", err)
		env, err := s.Delete(ctx, r)
		require.NoError(t, err)
		require.ElementsMatch(t, plan.DeleteLogins, env.Data.LoginsDeleted)
		deleted(t, "leaving")

		// The name can be used again, and the app of the old database is not let in.
		before = served.Load()
		env2, err := s.Create(ctx, CreateRequest{Database: "leaving", Pool: true, Passwords: passwords("another-app-0123456789abcdef")})
		require.NoError(t, err)
		require.True(t, env2.Changed)
		require.NoError(t, works("leaving", "leaving_app", "another-app-0123456789abcdef"))
		require.Equal(t, before, served.Load())
		stillOpen(t)
	})

	t.Run("a pooler that does not answer, then again", func(t *testing.T) {
		create("wiki", false)
		sh(t, "pkill -STOP -x pgbouncer")
		cont := func() { sh(t, "pkill -CONT -x pgbouncer") }
		env, err := pool("wiki", true)
		cont()
		require.Error(t, err)
		require.False(t, env.OK)
		t.Logf("%s: %s", env.Error.Code, env.Error.Message)
		stillOpen(t)

		env, err = pool("wiki", true)
		require.NoError(t, err)
		require.NoError(t, works("wiki", "wiki_app", appPassword))
		stillOpen(t)
	})

	t.Run("a pooler that stops answering halfway, then again", func(t *testing.T) {
		const fourth = "fourth-password-0123456789abcdef"
		// The password is asked for after every check, right before the change.
		env, err := s.Rotate(ctx, RotateRequest{Login: "myapp_app", Confirm: "myapp_app",
			Password: func(context.Context, dbmodel.State) (Credential, error) {
				sh(t, "pkill -STOP -x pgbouncer")
				return Credential{Password: fourth}, nil
			}})
		sh(t, "pkill -CONT -x pgbouncer")
		require.Equal(t, core.CodePartial, core.CodeOf(err), "%v", err)
		require.True(t, env.Changed)
		require.Equal(t, statusDone, env.Steps[0].Status)
		t.Logf("%s: %s", env.Error.Code, env.Error.Message)
		stillOpen(t)

		env, err = rotate("myapp_app", fourth)
		require.NoError(t, err)
		require.Equal(t, statusUnchanged, env.Steps[0].Status)
		require.NoError(t, works("myapp", "myapp_app", fourth))
		stillOpen(t)
	})

	t.Run("an edited file is left alone", func(t *testing.T) {
		const ini = "/etc/pgbouncer/pgbouncer.ini"
		original, err := os.ReadFile(ini)
		require.NoError(t, err)
		edited := bytes.Replace(original, []byte("[pgbouncer]"), []byte("* = host=127.0.0.1\n\n[pgbouncer]"), 1)
		require.NoError(t, os.WriteFile(ini, edited, 0o640))
		defer func() { require.NoError(t, os.WriteFile(ini, original, 0o640)) }()
		_, err = pool("wiki", false)
		require.Equal(t, core.CodeSafety, core.CodeOf(err), "%v", err)
		now, err := os.ReadFile(ini)
		require.NoError(t, err)
		require.Equal(t, string(edited), string(now))
	})

	t.Run("taken out, but a group leads to another pooled database", func(t *testing.T) {
		create("blog", true)
		sh(t, `sudo -u postgres psql -v ON_ERROR_STOP=1 -c 'CREATE ROLE shop_guests' -c 'GRANT CONNECT ON DATABASE shop TO shop_guests' -c 'GRANT shop_guests TO blog_app'`)
		require.NoError(t, works("shop", "blog_app", appPassword))
		env, err := pool("blog", false)
		require.NoError(t, err)
		require.Error(t, works("blog", "blog_app", appPassword))
		require.NoError(t, works("shop", "blog_app", appPassword), "only blog was to be taken out")
		require.Len(t, env.Warnings, 1)
		require.Contains(t, env.Warnings[0], "blog_app")
		require.NotContains(t, env.Warnings[0], "blog_readonly", "nothing needs that one")
		stillOpen(t)
	})

	t.Run("made again since it was shown", func(t *testing.T) {
		create("notes", true)
		shown, err := s.PlanDelete(ctx, "notes")
		require.NoError(t, err)
		remove := func(oid uint32) error {
			_, err := s.Delete(ctx, DeleteRequest{Database: "notes", Confirm: "notes", OID: &oid,
				EndConnections: []string{"notes_app", "notes_readonly"}, DeleteLogins: shown.DeleteLogins})
			return err
		}
		require.NoError(t, remove(shown.OID))
		create("notes", true)
		for _, oid := range []uint32{shown.OID, 0} { // 0: only leftovers were shown
			err := remove(oid)
			require.Equal(t, core.CodeConflict, core.CodeOf(err))
			require.ErrorContains(t, err, "made again")
		}
		require.NoError(t, works("notes", "notes_app", appPassword))
		stillOpen(t)
	})

	t.Run("a deleted login does not block the others", func(t *testing.T) {
		sh(t, `sudo -u postgres psql -v ON_ERROR_STOP=1 -c 'DROP DATABASE wiki WITH (FORCE)' -c 'DROP ROLE wiki_app' -c 'DROP ROLE wiki_readonly'`)
		env, err := rotate("myapp_app", otherPassword)
		require.NoError(t, err)
		require.NotEmpty(t, env.Warnings)
		require.NoError(t, works("myapp", "myapp_app", otherPassword))
		stillOpen(t)
	})

	_, err = held.Exec(ctx, "COMMIT")
	require.NoError(t, err)
	require.NotContains(t, sh(t, "cat /var/log/systemctl.log"), "restart")
	log, err := json.Marshal(s.audit.audit)
	require.NoError(t, err)
	for _, secret := range []string{appPassword, readPassword, otherPassword, "SCRAM-SHA"} {
		require.NotContains(t, string(log), secret)
	}
}
