package pgbouncer

import (
	"context"
	"encoding/csv"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// PgBouncer keeps its old configuration when it rejects a new one, and a reload
// by signal reports neither outcome. This file asks the running PgBouncer what
// it uses, and logs in through it to see that a new password works.

const (
	// proofWait is how long a new password may take to work through PgBouncer.
	proofWait = 30 * time.Second
	proofPoll = 50 * time.Millisecond

	retryKey = "server_login_retry"
)

// socketDirs are the places of PgBouncer's Unix socket. indiepg's configuration
// names none, so it is PgBouncer's built-in default, the first one.
var socketDirs = []string{"/tmp", "/var/run/postgresql"}

// Proof is a login that has to work through the pooler after a change.
type Proof struct {
	Login     string
	Password  dbmodel.Password
	Databases []string
}

// console runs one command in PgBouncer's admin console. PgBouncer lets the OS
// user it runs as in over the Unix socket without a password. requirepeer makes
// sure that nobody else is listening there.
func (m *Manager) console(ctx context.Context, port int, command string) ([]map[string]string, error) {
	dir := socketDirs[0]
	for _, d := range socketDirs {
		if _, err := os.Stat(filepath.Join(d, ".s.PGSQL."+strconv.Itoa(port))); err == nil {
			dir = d
			break
		}
	}
	res, err := m.runner.Run(ctx, exec.RunSpec{
		Name: "psql",
		Args: []string{"-X", "--csv", "-c", command,
			"host=" + dir + " port=" + strconv.Itoa(port) + " user=pgbouncer dbname=pgbouncer requirepeer=" + defaultAdminUser + " connect_timeout=5"},
		AsUser: defaultAdminUser, Dir: "/", Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, core.ExecError("pgbouncer: %s failed in PgBouncer's admin console", strings.Fields(command)[0]).
			WithHint("check `journalctl -u pgbouncer`").Wrap(err)
	}
	if !strings.HasPrefix(command, "SHOW ") {
		return nil, nil
	}
	records, err := csv.NewReader(strings.NewReader(res.Stdout)).ReadAll()
	if err != nil || len(records) == 0 {
		return nil, core.InternalError("pgbouncer: unexpected answer to %s", command).Wrap(err)
	}
	rows := make([]map[string]string, 0, len(records)-1)
	for _, record := range records[1:] {
		row := make(map[string]string, len(record))
		for i, value := range record {
			row[records[0][i]] = value
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// loadedState is what the running PgBouncer uses, as opposed to what is in its
// files.
type loadedState struct {
	databases, users []string
	sizes            map[string]int
	retry            string
}

func (m *Manager) loaded(ctx context.Context, port int) (loadedState, error) {
	l := loadedState{sizes: map[string]int{}}
	databases, err := m.console(ctx, port, "SHOW DATABASES")
	if err != nil {
		return l, err
	}
	for _, row := range databases {
		if row["name"] != "pgbouncer" { // the console itself
			l.databases = append(l.databases, row["name"])
		}
	}
	config, err := m.console(ctx, port, "SHOW CONFIG")
	if err != nil {
		return l, err
	}
	for _, row := range config {
		if row["key"] == retryKey {
			l.retry = row["value"]
		}
		if slices.Contains(sizeKeys, row["key"]) {
			if n, err := strconv.Atoi(row["value"]); err == nil {
				l.sizes[row["key"]] = n
			}
		}
	}
	users, err := m.console(ctx, port, "SHOW USERS")
	if err != nil {
		return l, err
	}
	for _, row := range users {
		l.users = append(l.users, row["name"])
	}
	return l, nil
}

// differs says how PgBouncer's state deviates from an installed file; "" if it
// does not. A catch-all route creates databases on demand, so those are not
// compared.
func (l loadedState) differs(file layout, users []string) string {
	if !slices.Contains(file.routes, "*") {
		for _, name := range file.routes {
			if !slices.Contains(l.databases, name) {
				return "it does not route " + strconv.Quote(name)
			}
		}
		for _, name := range l.databases {
			if !slices.Contains(file.routes, name) {
				return "it still routes " + strconv.Quote(name)
			}
		}
	}
	if key := l.otherSize(file); key != "" {
		return "its " + key + " is " + strconv.Itoa(l.sizes[key]) + ", not " + strconv.Itoa(file.sizes[key])
	}
	for _, name := range users {
		if !slices.Contains(l.users, name) {
			return "it does not know the login " + strconv.Quote(name)
		}
	}
	return ""
}

func (l loadedState) otherSize(file layout) string {
	for _, key := range sizeKeys {
		if want, ok := file.sizes[key]; ok && l.sizes[key] != want {
			return key
		}
	}
	return ""
}

// reload makes PgBouncer read its files again and proves that it uses them: a
// rejected configuration is an error, even though PgBouncer keeps running.
func (m *Manager) reload(ctx context.Context, port int, users []string) error {
	if _, err := m.console(ctx, port, "RELOAD"); err != nil {
		return core.ExecError("pgbouncer: PgBouncer did not take the new configuration").
			WithHint("check `journalctl -u pgbouncer`").Wrap(err)
	}
	raw, err := readNoFollow(m.ConfigPath())
	if err != nil {
		return core.InternalError("pgbouncer: read %q", m.ConfigPath()).Wrap(err)
	}
	loaded, err := m.loaded(ctx, port)
	if err != nil {
		return err
	}
	if diff := loaded.differs(parseLayout(string(raw), routeSuffix(0)), users); diff != "" {
		return core.ExecError("pgbouncer: PgBouncer does not use the new configuration after the reload: %s", diff).
			WithHint("check `journalctl -u pgbouncer`")
	}
	return nil
}

// poolUse is what one database uses right now.
type poolUse struct {
	busiest int // the pool with the highest demand
	total   int
}

// poolDemand adds the open server connections and the waiting clients of every
// pool. PgBouncer closes idle server connections only after
// server_idle_timeout, so this covers the last few minutes, not one instant.
func (m *Manager) poolDemand(ctx context.Context, port int) (map[string]poolUse, error) {
	rows, err := m.console(ctx, port, "SHOW POOLS")
	if err != nil {
		return nil, err
	}
	use := map[string]poolUse{}
	for _, row := range rows {
		n := 0
		for _, column := range []string{"sv_active", "sv_active_cancel", "sv_being_canceled", "sv_idle", "sv_used", "sv_tested", "sv_login", "cl_waiting"} {
			count, err := strconv.Atoi(row[column])
			if err != nil {
				return nil, core.InternalError("pgbouncer: SHOW POOLS has no usable column %s", column)
			}
			n += count
		}
		u := use[row["database"]]
		u.busiest, u.total = max(u.busiest, n), u.total+n
		use[row["database"]] = u
	}
	return use, nil
}

// prove logs in through the pooler with each new password. PgBouncer derives its
// own logins to Postgres from the last client login, so this is also what lets
// it open connections again after a password change. If it already failed to, it
// would refuse clients for server_login_retry (15 s); that wait is switched off
// until the login works.
func (m *Manager) prove(ctx context.Context, settings Settings, proofs []Proof) error {
	for _, p := range proofs {
		for _, database := range p.Databases {
			if m.login(ctx, settings, p, database) == nil {
				continue
			}
			if err := m.retryLogin(ctx, settings, p, database); err != nil {
				return core.ExecError("pgbouncer: the login %q does not work through the pooler on database %q", p.Login, database).
					WithHint("check `journalctl -u pgbouncer`").Wrap(err)
			}
		}
	}
	return nil
}

func (m *Manager) retryLogin(ctx context.Context, settings Settings, p Proof, database string) error {
	defer m.dropLoginRetry(ctx, settings.ListenPort)()
	deadline := time.Now().Add(m.proofWait)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(proofPoll):
		}
		err := m.login(ctx, settings, p, database)
		if err == nil || time.Now().After(deadline) {
			return err
		}
	}
}

// dropLoginRetry sets server_login_retry to 0 in the running PgBouncer only and
// returns what puts it back. A reload puts it back too.
func (m *Manager) dropLoginRetry(ctx context.Context, port int) (restore func()) {
	none := func() {}
	config, err := m.console(ctx, port, "SHOW CONFIG")
	if err != nil {
		return none
	}
	at := slices.IndexFunc(config, func(row map[string]string) bool { return row["key"] == retryKey })
	if at < 0 {
		return none
	}
	if _, err := m.console(ctx, port, "SET "+retryKey+" = 0"); err != nil {
		return none
	}
	return func() {
		ctx, cancel := rollbackContext(ctx)
		defer cancel()
		if _, err := m.console(ctx, port, "SET "+retryKey+" = "+config[at]["value"]); err != nil {
			m.log.Warn("PgBouncer's server_login_retry stays 0 until the next reload")
		}
	}
}

// loginThroughPooler opens one connection like an app would and runs a query, so
// that both PgBouncer and Postgres accept the password.
func loginThroughPooler(ctx context.Context, s Settings, p Proof, database string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The empty connection string would read PG* variables, so every field that
	// matters is set here; the password is in no string that could be printed.
	config, err := pgconn.ParseConfig("sslmode=disable")
	if err != nil {
		return core.InternalError("pgbouncer: connection settings").Wrap(err)
	}
	config.Host, config.Port = poolerHost(s.ListenAddr), uint16(s.ListenPort)
	config.User, config.Password, config.Database = p.Login, p.Password.Reveal(), database
	config.Fallbacks, config.TLSConfig = nil, nil
	config.RuntimeParams = map[string]string{"application_name": "indiepg"}
	conn, err := pgconn.ConnectConfig(ctx, config)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, "SELECT 1").ReadAll()
	return err
}

// poolerHost picks an address PgBouncer listens on, loopback if possible.
func poolerHost(listenAddr string) string {
	addrs := strings.Split(listenAddr, ",")
	for _, a := range addrs {
		ip := net.ParseIP(strings.TrimSpace(a))
		if strings.TrimSpace(a) == "*" || (ip != nil && ip.IsUnspecified() && ip.To4() != nil) {
			return loopbackHost
		}
		if ip != nil && ip.IsLoopback() {
			return ip.String()
		}
	}
	return strings.TrimSpace(addrs[0])
}
