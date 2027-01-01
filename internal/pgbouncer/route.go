package pgbouncer

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// This file changes the pooler for ONE database or login while others are using
// it. Enable cannot do that: it may restart PgBouncer, which disconnects every
// pooled app. The functions here share Enable's building blocks but only ever
// reload, and they refuse whenever a reload could bring in anything else.

// RouteSource is what a route change reads from Postgres: the verifiers for the
// user list, max_connections, which the pool sizes are derived from, and which
// databases exist.
type RouteSource interface {
	VerifierSource
	CurrentTuning(ctx context.Context) (pg.TuningStatus, error)
	ListDatabases(ctx context.Context) ([]pg.DatabaseInfo, error)
}

var _ RouteSource = (*pg.Manager)(nil)

// RouteParams describes one change.
type RouteParams struct {
	Database string
	On       bool
	// Logins are added to the user list when On, and taken out of it otherwise.
	// The caller decides which logins may go; a login another pooled database
	// still uses must not be listed.
	Logins []string
	// Pending marks a preview made before Database and Logins exist in Postgres,
	// so their passwords cannot be checked yet. ApplyRoute ignores it.
	Pending bool
	// Proofs are tried through the pooler before the change counts as done.
	Proofs []Proof
}

// PoolShare is the pool of one database before and after a change. nil means
// the database is not pooled at that point.
type PoolShare struct {
	Name string `json:"name"`
	Now  *int   `json:"pool_size_now"`
	New  *int   `json:"pool_size_new"`
}

// PoolPreview says what a route change does to every pooled database. The
// server's connections are divided among them, so adding one shrinks the rest.
type PoolPreview struct {
	Enabled   bool        `json:"enabled"`
	Port      int         `json:"port"`
	Databases []PoolShare `json:"databases"`
	// The logins that may use the pooler from now on, or no longer.
	LoginsAdded   []string `json:"logins_added"`
	LoginsRemoved []string `json:"logins_removed"`

	// Changed is false when the database and its logins are routed as asked.
	Changed  bool     `json:"-"`
	Warnings []string `json:"-"`
}

// RouteStatus is the pooler as far as databases and logins are concerned.
type RouteStatus struct {
	Enabled   bool
	Port      int
	Databases []string
	Logins    []string
	// EveryDatabase is set for a pooler from before databases were chosen by name:
	// it routes all of them, and Databases is empty.
	EveryDatabase bool
	// Unsaved are the logins that PgBouncer has but the settings do not: a change
	// of the pooler was interrupted between the two.
	Unsaved []string
	// PoolSize is the installed pool size per login and database; nil if unknown.
	PoolSize *int
}

// Pooled reports whether traffic for the database goes through a running pooler
// setup, i.e. it is routed and the pooler is on.
func (s RouteStatus) Pooled(database string) bool {
	return s.Enabled && (s.EveryDatabase || slices.Contains(s.Databases, database))
}

// Accepts reports whether login is in the user list of an enabled pooler.
func (s RouteStatus) Accepts(login string) bool {
	return s.Enabled && slices.Contains(s.Logins, login)
}

// Routes reads the stored settings and the installed pool size. It changes
// nothing and needs neither Postgres nor a running PgBouncer.
func (m *Manager) Routes(ctx context.Context, state PoolerState) (RouteStatus, error) {
	enabled, err := IsEnabled(ctx, state)
	if err != nil {
		return RouteStatus{}, err
	}
	settings, err := LoadSettings(ctx, state)
	if err != nil {
		return RouteStatus{}, err
	}
	status := RouteStatus{
		Enabled: enabled, Port: settings.ListenPort,
		Databases: settings.Databases, Logins: settings.Roles,
		EveryDatabase: enabled && len(settings.Databases) == 0,
	}
	if live, err := readNoFollow(m.ConfigPath()); enabled && err == nil {
		status.PoolSize = parseLayout(string(live), routeSuffix(0)).poolSize()
	}
	if live, err := readNoFollow(m.UserlistPath()); enabled && err == nil {
		for _, line := range strings.Split(string(live), "\n") {
			if name, ok := userlistName(line); ok && !slices.Contains(settings.Roles, name) {
				status.Unsaved = append(status.Unsaved, name)
			}
		}
	}
	return status, nil
}

// PreviewRoute runs every check of ApplyRoute and says what would change. It
// writes nothing.
func (m *Manager) PreviewRoute(ctx context.Context, src RouteSource, state PoolerState, p RouteParams) (PoolPreview, error) {
	plan, err := m.planRoute(ctx, src, state, p)
	return plan.preview, err
}

// ApplyRoute adds a database to the pooler or takes it out, with its logins.
// PgBouncer is reloaded, never restarted, so clients of the other databases stay
// connected. The settings are saved last: an interrupted run leaves them behind
// the files, and running it again finishes the job. A failed change is undone.
func (m *Manager) ApplyRoute(ctx context.Context, src RouteSource, state PoolerState, p RouteParams) (PoolPreview, error) {
	p.Pending = false
	plan, err := m.planRoute(ctx, src, state, p)
	res := plan.preview
	if err != nil || (!p.On && !plan.preview.Changed) {
		return res, err
	}
	before, err := snapshotManagedFile(m.ConfigPath(), confFileMode)
	if err != nil {
		return res, err
	}
	undo := func(cause error) error { return m.undoRoute(ctx, plan, before, cause) }

	configChanged, err := m.EnsureConfig(ctx, plan.config)
	if err != nil {
		return res, err
	}
	usersChanged, err := m.EnsureUserlist(ctx, plan.entries(plan.next.Roles))
	if err != nil {
		return res, undo(err)
	}
	res.Changed = res.Changed || configChanged || usersChanged
	// It reloads even if both files were right: an earlier run may have stopped
	// after writing them, and a reload costs nobody a connection.
	if err := m.reload(ctx, plan.next.ListenPort, plan.next.Roles); err != nil {
		return res, undo(err)
	}
	if err := m.prove(ctx, plan.next, p.Proofs); err != nil {
		return res, undo(err)
	}
	if !slices.Equal(plan.previous.Databases, plan.next.Databases) || !slices.Equal(plan.previous.Roles, plan.next.Roles) {
		if err := saveSettings(ctx, state, plan.next); err != nil {
			return res, undo(err)
		}
	}
	m.log.InfoCtx(ctx, "PgBouncer routes applied",
		"databases", len(plan.next.Databases), "roles", len(plan.next.Roles), "changed", res.Changed)
	return res, nil
}

// PreviewReapply runs every check of Reapply. pending names logins whose
// password is about to be set and therefore cannot be checked yet.
func (m *Manager) PreviewReapply(ctx context.Context, src RouteSource, state PoolerState, pending ...string) (warnings []string, err error) {
	settings, live, err := m.checkReapply(ctx, src, state)
	if err != nil {
		return nil, err
	}
	loaded, err := m.loaded(ctx, settings.ListenPort)
	if err != nil {
		return nil, err
	}
	// Nothing but passwords may change, but a reload loads pgbouncer.ini too.
	if diff := loaded.differs(live, nil); diff != "" {
		return nil, unloadedError(reapplyOperation, m.ConfigPath(), diff)
	}
	_, gone, err := readVerifiers(ctx, src, settings.Roles, pending)
	return goneWarnings(nil, gone), err
}

// Reapply brings the user list up to date with the passwords stored in Postgres,
// reloads PgBouncer and tries proofs. It leaves pgbouncer.ini and the settings
// alone. Nothing is undone after a failure: Postgres has the new passwords by
// now, so the old list would lock their logins out for good. Running it again
// finishes the job.
func (m *Manager) Reapply(ctx context.Context, src RouteSource, state PoolerState, proofs ...Proof) (changed bool, err error) {
	settings, _, err := m.checkReapply(ctx, src, state)
	if err != nil {
		return false, err
	}
	verifiers, gone, err := readVerifiers(ctx, src, settings.Roles, nil)
	if err != nil {
		return false, err
	}
	if changed, err = m.EnsureUserlist(ctx, entriesOf(verifiers, settings.Roles)); err != nil {
		return changed, err
	}
	if err := m.reload(ctx, settings.ListenPort, without(settings.Roles, gone)); err != nil {
		return changed, err
	}
	return changed, m.prove(ctx, settings, proofs)
}

const reapplyOperation = "update the pooler's user list"

func (m *Manager) checkReapply(ctx context.Context, src RouteSource, state PoolerState) (Settings, layout, error) {
	settings, err := m.loadRunning(ctx, src, state, reapplyOperation, "")
	if err != nil {
		return Settings{}, layout{}, err
	}
	// Only the fixed lines are compared, so any valid pool will do here.
	pool := RecommendPool(0, settings.Profile)
	pool.DatabaseCount = max(1, len(settings.Databases))
	pool.PgMaxConnections = reservedForAdmin + pool.DatabaseCount*pool.MaxDatabaseConnections
	routed := settings.Databases
	if len(routed) == 0 {
		routed = []string{"*"}
	}
	live, err := m.checkLiveConfig(reapplyOperation, m.configParams(settings, pool), routed, "")
	if err != nil {
		return Settings{}, layout{}, err
	}
	return settings, live, m.checkLiveUserlist(reapplyOperation, settings.Roles)
}

// routePlan is a change that passed every check.
type routePlan struct {
	previous, next Settings
	config         ConfigParams
	verifiers      map[string]string // of the logins in previous and next
	preview        PoolPreview
}

func (p routePlan) entries(roles []string) []UserlistEntry { return entriesOf(p.verifiers, roles) }

func entriesOf(verifiers map[string]string, roles []string) []UserlistEntry {
	var entries []UserlistEntry
	for _, name := range roles {
		if v, ok := verifiers[name]; ok {
			entries = append(entries, UserlistEntry{Username: name, Verifier: v})
		}
	}
	return entries
}

func (m *Manager) planRoute(ctx context.Context, src RouteSource, state PoolerState, p RouteParams) (routePlan, error) {
	const operation = "change the pooled databases"
	previous, err := m.loadRunning(ctx, src, state, operation, p.Database)
	if err != nil {
		return routePlan{}, err
	}
	if len(previous.Databases) == 0 {
		return routePlan{}, refuse(operation, "choose the pooled databases by name on the panel's Pooler page first",
			"PgBouncer routes every database (a catch-all route), and naming single ones would cut off the others")
	}
	var pending []string
	if p.Pending {
		pending = p.Logins
	}
	verifiers, goneRoles, err := readVerifiers(ctx, src, append(slices.Clone(previous.Roles), p.Logins...), pending)
	if err != nil {
		return routePlan{}, err
	}
	databases, err := src.ListDatabases(ctx)
	if err != nil {
		return routePlan{}, err
	}
	// A login deleted in Postgres cannot be used any more, and must not block
	// changes to the others. A database that is not in the list keeps its route:
	// it may only be closed or renamed for a while, by maintenance or an import.
	goneDatabases := slices.DeleteFunc(slices.Clone(previous.Databases), func(n string) bool {
		return n == p.Database || slices.ContainsFunc(databases, func(d pg.DatabaseInfo) bool { return d.Name == n })
	})
	next := previous
	next.Databases = without(previous.Databases, []string{p.Database})
	if p.On {
		for _, login := range p.Logins {
			if slices.Contains(goneRoles, login) {
				return routePlan{}, core.NotFoundError("pgbouncer: the login %q does not exist in Postgres", login)
			}
		}
		next.Databases = append(next.Databases, p.Database)
		next.Roles = append(without(previous.Roles, goneRoles), p.Logins...)
	} else {
		next.Roles = without(previous.Roles, append(slices.Clone(goneRoles), p.Logins...))
		if len(next.Databases) == 0 {
			return routePlan{}, refuse(operation, "to stop pooling altogether, turn the pooler off on the panel's Pooler page",
				"%q is the only pooled database, and PgBouncer cannot run without one", p.Database)
		}
	}
	if next, err = NormalizeSettings(next); err != nil {
		return routePlan{}, err
	}
	if len(next.Roles) == 0 {
		return routePlan{}, refuse(operation, "choose the logins on the panel's Pooler page",
			"no login would be left that may use the pooler")
	}

	tuning, err := src.CurrentTuning(ctx)
	if err != nil {
		return routePlan{}, err
	}
	if tuning.Applied == nil {
		return routePlan{}, core.ExecError("pgbouncer: cannot size the pool while Postgres is unreachable")
	}
	pool, err := RecommendPoolForDatabases(tuning.Applied.MaxConnections, next.Profile, len(next.Databases))
	if err != nil {
		return routePlan{}, err
	}
	config := m.configParams(next, pool)
	live, err := m.checkLiveConfig(operation, config, previous.Databases, p.Database)
	if err != nil {
		return routePlan{}, err
	}
	if err := m.checkLiveUserlist(operation, append(slices.Clone(previous.Roles), p.Logins...)); err != nil {
		return routePlan{}, err
	}
	if err := m.checkLiveSizes(operation, live, tuning.Applied.MaxConnections, previous.Profile); err != nil {
		return routePlan{}, err
	}
	loaded, err := m.loaded(ctx, previous.ListenPort)
	if err != nil {
		return routePlan{}, err
	}
	// Other databases than in the file mean an interrupted change, which this one
	// repairs. The same databases with other sizes mean a SET in the console,
	// which the reload would take back.
	if key := loaded.otherSize(live); key != "" && sameNames(loaded.databases, live.routes) {
		return routePlan{}, unloadedError(operation, m.ConfigPath(), loaded.differs(live, nil))
	}

	plan := routePlan{previous: previous, next: next, config: config, verifiers: verifiers}
	plan.preview = PoolPreview{
		Enabled: true, Port: next.ListenPort, Databases: []PoolShare{},
		LoginsAdded: without(next.Roles, previous.Roles), LoginsRemoved: without(previous.Roles, next.Roles),
		Changed: !slices.Equal(previous.Databases, next.Databases) || !slices.Equal(previous.Roles, next.Roles) ||
			slices.Contains(live.routes, p.Database) != p.On || slices.Contains(loaded.databases, p.Database) != p.On,
		Warnings: goneWarnings(goneDatabases, goneRoles),
	}
	names := append(slices.Clone(previous.Databases), next.Databases...)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		share := PoolShare{Name: name}
		if now, ok := loaded.sizes["default_pool_size"]; ok && slices.Contains(previous.Databases, name) {
			share.Now = &now
		}
		if slices.Contains(next.Databases, name) {
			size := pool.DefaultPoolSize
			share.New = &size
		}
		plan.preview.Databases = append(plan.preview.Databases, share)
	}
	if p.On {
		err = m.checkPoolFloor(ctx, operation, next, pool, loaded, p.Database)
	}
	return plan, err
}

// checkLiveSizes refuses if the installed pool sizes are not the ones indiepg
// gives this many databases: this change recalculates all of them, so somebody's
// own numbers would silently go.
func (m *Manager) checkLiveSizes(operation string, live layout, maxConns int, profile pg.WorkloadProfile) error {
	want, err := RecommendPoolForDatabases(maxConns, profile, len(live.routes))
	if err != nil {
		return err
	}
	for i, size := range []int{want.MaxClientConn, want.DefaultPoolSize, want.MaxDatabaseConnections, want.MinPoolSize, want.ReservePoolSize, want.ServerIdleTimeout} {
		if now := live.sizes[sizeKeys[i]]; now != size {
			return refuse(operation, "save the panel's Pooler page to set all pool sizes again, then try again",
				"%s sets %s to %d where indiepg would set %d (edited by hand, or Postgres' max_connections changed since), and this change would replace all pool sizes",
				m.ConfigPath(), sizeKeys[i], now, size)
		}
	}
	return nil
}

// poolMargin is the size a pool needs for a demand of n connections: a quarter
// more, at least two.
func poolMargin(n int) int { return n + max(2, (n+3)/4) }

// checkPoolFloor refuses to add a database if that takes connections from the
// others which they are using. The rule: no pool goes below poolSizeFloor, and
// none below what it uses now plus a quarter, at least two.
func (m *Manager) checkPoolFloor(ctx context.Context, operation string, next Settings, pool PoolRecommendation, loaded loadedState, added string) error {
	if pool.DefaultPoolSize >= loaded.sizes["default_pool_size"] && pool.MaxDatabaseConnections >= loaded.sizes["max_db_connections"] {
		return nil
	}
	demand, err := m.poolDemand(ctx, next.ListenPort)
	if err != nil {
		return err
	}
	const hint = "raise Postgres' max_connections on the panel's tuning page, take another database out of the pooler, or try again when it is quieter"
	const rule = "a pool must keep at least 5 connections, and what it uses now plus a quarter (at least 2)"
	for _, name := range next.Databases {
		if name == added {
			continue
		}
		use := demand[name]
		if need := max(poolSizeFloor, poolMargin(use.busiest)); pool.DefaultPoolSize < need {
			return refuse(operation, hint, "the pool of %q would shrink from %d to %d connections, but it needs %d (one of its pools uses %d now); %s",
				name, loaded.sizes["default_pool_size"], pool.DefaultPoolSize, need, use.busiest, rule)
		}
		if need := poolMargin(use.total); pool.MaxDatabaseConnections < need {
			return refuse(operation, hint, "the limit of %q would go from %d to %d connections, but it needs %d (it uses %d now); %s",
				name, loaded.sizes["max_db_connections"], pool.MaxDatabaseConnections, need, use.total, rule)
		}
	}
	return nil
}

func without(names, drop []string) []string {
	return slices.DeleteFunc(append([]string{}, names...), func(n string) bool { return slices.Contains(drop, n) })
}

func sameNames(a, b []string) bool { return len(without(a, b)) == 0 && len(without(b, a)) == 0 }

func goneWarnings(databases, roles []string) []string {
	var out []string
	for _, name := range databases {
		out = append(out, "the pooled database "+strconv.Quote(name)+" cannot be reached in Postgres now; its route stays. If it is gone for good, remove it on the panel's Pooler page")
	}
	for _, name := range roles {
		out = append(out, "the login "+strconv.Quote(name)+" no longer exists; it is left out of the pooler's user list")
	}
	return out
}

func unloadedError(operation, path, diff string) error {
	return refuse(operation, "save the panel's Pooler page to bring both together, then try again",
		"the running PgBouncer does not match %s (%s), and a reload would change that too", path, diff)
}

// loadRunning returns the settings of a pooler that is on and running. Anything
// else is refused: these functions never install, enable or start one. target is
// the database being changed, if any.
func (m *Manager) loadRunning(ctx context.Context, src RouteSource, state PoolerState, operation, target string) (Settings, error) {
	if m.runner == nil || src == nil || state == nil {
		return Settings{}, core.InternalError("pgbouncer: a route change requires a Runner, a source and a state store")
	}
	enabled, err := IsEnabled(ctx, state)
	if err != nil {
		return Settings{}, err
	}
	if !enabled {
		return Settings{}, refuse(operation, "turn it on once on the panel's Pooler page, then try again", "PgBouncer is off")
	}
	running, err := m.IsRunning(ctx)
	if err != nil {
		return Settings{}, err
	}
	if !running {
		return Settings{}, refuse(operation, "check `systemctl status pgbouncer`", "PgBouncer is turned on but not running")
	}
	settings, err := LoadSettings(ctx, state)
	if err != nil {
		return Settings{}, err
	}
	// The settings are saved last, so a deletion killed just before that leaves a
	// database that neither the file nor Postgres has any more. It must not block
	// the others. The target stays, or its change would not count as one.
	raw, err := m.readLive(operation, m.ConfigPath())
	if err != nil {
		return Settings{}, err
	}
	live := parseLayout(raw, routeSuffix(0)).routes
	lost := without(settings.Databases, append(live, target))
	if len(lost) == 0 || len(lost) == len(settings.Databases) {
		return settings, nil
	}
	databases, err := src.ListDatabases(ctx)
	if err != nil {
		return Settings{}, err
	}
	for _, d := range databases {
		lost = without(lost, []string{d.Name})
	}
	settings.Databases = without(settings.Databases, lost)
	return settings, nil
}

func (m *Manager) configParams(s Settings, pool PoolRecommendation) ConfigParams {
	return ConfigParams{
		Pool: pool, ListenPort: s.ListenPort, ListenAddr: s.ListenAddr,
		Databases: s.Databases, AuthFile: m.UserlistPath(),
	}
}

// readVerifiers returns the stored password verifiers by login, and the logins
// that do not exist in Postgres. pending logins are not looked up.
func readVerifiers(ctx context.Context, src RouteSource, roles, pending []string) (verifiers map[string]string, gone []string, err error) {
	roles = without(roles, pending)
	slices.Sort(roles)
	roles = slices.Compact(roles)
	verifiers = map[string]string{}
	if len(roles) == 0 {
		return verifiers, nil, nil
	}
	found, err := src.RoleVerifiers(ctx, roles)
	if core.CodeOf(err) == core.CodeNotFound {
		// The lookup is all or nothing; find out which ones are left.
		found = nil
		for _, role := range roles {
			one, err := src.RoleVerifiers(ctx, []string{role})
			if core.CodeOf(err) == core.CodeNotFound {
				gone = append(gone, role)
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			found = append(found, one...)
		}
	} else if err != nil {
		return nil, nil, err
	}
	for _, v := range found {
		verifiers[v.Name] = v.Verifier
	}
	if len(verifiers) == 0 {
		return verifiers, gone, nil
	}
	// Refuse a login PgBouncer cannot check (an md5 password, say) before
	// anything is written, not halfway through.
	_, err = RenderUserlist(entriesOf(verifiers, roles))
	return verifiers, gone, err
}

// undoRoute puts the previous routes and logins back after a failed change and
// makes PgBouncer use them. The user list is written with today's passwords, not
// with the old bytes, which may hold passwords Postgres no longer accepts.
func (m *Manager) undoRoute(ctx context.Context, plan routePlan, config managedFileSnapshot, cause error) error {
	ctx, cancel := rollbackContext(ctx)
	defer cancel()
	_, usersErr := m.EnsureUserlist(ctx, plan.entries(plan.previous.Roles))
	if err := errors.Join(restoreManagedSnapshot(config), usersErr); err != nil {
		return core.InternalError("pgbouncer: the change failed and the previous files could not be put back").
			WithHint("run the same command again, or save the panel's Pooler page").Wrap(errors.Join(cause, err))
	}
	return m.settle(ctx, plan.previous.ListenPort, cause)
}

// settle makes PgBouncer use the files that were put back after a failed change and
// returns what to tell the operator. It starts PgBouncer only if it is down; it
// never restarts it.
func (m *Manager) settle(ctx context.Context, port int, cause error) error {
	if running, err := m.IsRunning(ctx); err == nil && !running {
		if err := m.systemctl(ctx, "start"); err != nil {
			return core.InternalError("pgbouncer: PgBouncer stopped during the change and could not be started again; it is down").
				WithHint("check `journalctl -u pgbouncer`").Wrap(errors.Join(cause, err))
		}
		return core.ExecError("pgbouncer: PgBouncer stopped during the change; the previous files are back and it was started again, so pooled apps had to reconnect").
			Wrap(cause)
	}
	if err := m.reload(ctx, port, nil); err != nil {
		return core.ExecError("pgbouncer: the change failed; the previous files are back, but PgBouncer does not use them yet").
			WithHint("check `journalctl -u pgbouncer`, then try again").Wrap(errors.Join(cause, err))
	}
	return core.ExecError("pgbouncer: the change failed and was undone").Wrap(cause)
}

func (m *Manager) systemctl(ctx context.Context, verb string) error {
	_, err := m.runner.Run(ctx, exec.RunSpec{
		Name: "systemctl", Args: []string{verb, serviceName}, Timeout: commandTimeout,
	})
	return err
}

// sizeKeys are the settings derived from the pool sizing, in the order
// checkLiveSizes lists them. A route change may rewrite their values; every other
// line must stay as it is.
var sizeKeys = []string{
	"max_client_conn", "default_pool_size", "max_db_connections",
	"min_pool_size", "reserve_pool_size", "server_idle_timeout",
}

// layout is a pgbouncer.ini split into what a route change may touch (the routes
// and the pool sizes) and everything else.
type layout struct {
	routes []string
	sizes  map[string]int
	rest   []layoutLine
}

type layoutLine struct {
	number int
	text   string
}

func (l layout) poolSize() *int {
	if n, ok := l.sizes["default_pool_size"]; ok {
		return &n
	}
	return nil
}

func routeSuffix(port int) string {
	if port == 0 {
		port = defaultPGPort
	}
	return " = host=" + loopbackHost + " port=" + strconv.Itoa(port)
}

func parseLayout(text, suffix string) layout {
	l := layout{sizes: map[string]int{}}
	section := ""
	for i, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = line
		}
		if name, ok := strings.CutSuffix(line, suffix); ok && section == "[databases]" && (name == "*" || isRoutableDatabase(name)) {
			l.routes = append(l.routes, name)
			continue
		}
		if key, value, ok := strings.Cut(line, " = "); ok && section == "[pgbouncer]" && slices.Contains(sizeKeys, key) {
			if n, err := strconv.Atoi(value); err == nil {
				if _, twice := l.sizes[key]; !twice {
					l.sizes[key] = n
					l.rest = append(l.rest, layoutLine{i + 1, key + " ="})
					continue
				}
			}
		}
		l.rest = append(l.rest, layoutLine{i + 1, line})
	}
	return l
}

// describe names a line without its value: a hand-written line may hold a
// password.
func (l layoutLine) describe() string {
	key, _, found := strings.Cut(l.text, "=")
	key = strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(key, "#") || strings.HasPrefix(key, ";"):
		key = "a comment"
	case !found && !strings.HasPrefix(key, "["):
		key = "not a setting"
	case len(key) > 60:
		key = key[:60]
	}
	return "line " + strconv.Itoa(l.number) + " (" + strconv.Quote(key)[1:len(strconv.Quote(key))-1] + ")"
}

// checkLiveConfig refuses if the installed pgbouncer.ini holds anything but what
// indiepg wrote for these settings: installing the new file would drop it, and a
// reload would bring in edits nobody has loaded yet. target is the database being
// changed; an interrupted earlier run may have left its route either way.
func (m *Manager) checkLiveConfig(operation string, want ConfigParams, routed []string, target string) (layout, error) {
	desired, err := RenderConfig(want)
	if err != nil {
		return layout{}, err
	}
	raw, err := m.readLive(operation, m.ConfigPath())
	if err != nil {
		return layout{}, err
	}
	if !HasManagedMarker(raw) {
		return layout{}, refuse(operation, "", "%s was not written by indiepg", m.ConfigPath())
	}
	suffix := routeSuffix(want.PGPort)
	live, expected := parseLayout(raw, suffix), parseLayout(desired, suffix)

	var problems []string
	for _, name := range live.routes {
		if name != target && !slices.Contains(routed, name) {
			problems = append(problems, "the route of "+strconv.Quote(name)+" is not in the pooler settings")
		}
	}
	for _, name := range routed {
		if name != target && !slices.Contains(live.routes, name) {
			problems = append(problems, "the route of "+strconv.Quote(name)+" is missing")
		}
	}
	missing := slices.Clone(expected.rest)
	inOrder := len(live.rest) == len(expected.rest)
	for i, line := range live.rest {
		inOrder = inOrder && line.text == expected.rest[i].text
		at := slices.IndexFunc(missing, func(l layoutLine) bool { return l.text == line.text })
		if at < 0 {
			problems = append(problems, line.describe()+" is not from indiepg")
			continue
		}
		missing = slices.Delete(missing, at, at+1)
	}
	for _, line := range missing {
		key, _, _ := strings.Cut(line.text, " =")
		problems = append(problems, strconv.Quote(key)+" is missing or has another value")
	}
	if len(problems) == 0 && !inOrder {
		problems = append(problems, "the lines are in another order")
	}
	if len(problems) > 0 {
		return layout{}, driftError(operation, m.ConfigPath(), problems)
	}
	return live, nil
}

// userlistName returns the login of a line in the user list.
func userlistName(line string) (string, bool) {
	name, _, ok := strings.Cut(strings.TrimPrefix(line, `"`), `" "`)
	return name, ok && strings.HasPrefix(line, `"`)
}

// checkLiveUserlist refuses if the user list holds a login that is not in the
// settings, because rewriting the list would lock that login out.
func (m *Manager) checkLiveUserlist(operation string, known []string) error {
	raw, err := m.readLive(operation, m.UserlistPath())
	if err != nil {
		return err
	}
	var problems []string
	for i, line := range strings.Split(raw, "\n") {
		if line == "" {
			continue
		}
		if name, ok := userlistName(line); !ok {
			problems = append(problems, "line "+strconv.Itoa(i+1)+" is not from indiepg")
		} else if !slices.Contains(known, name) {
			problems = append(problems, "login "+strconv.Quote(name)+" is not in the pooler settings")
		}
	}
	if len(problems) > 0 {
		return driftError(operation, m.UserlistPath(), problems)
	}
	return nil
}

func (m *Manager) readLive(operation, path string) (string, error) {
	raw, err := readNoFollow(path)
	switch {
	case err == nil:
		return string(raw), nil
	case os.IsNotExist(err):
		return "", refuse(operation, "save the panel's Pooler page to write it again", "%s is missing", path)
	case errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR):
		return "", refuse(operation, "", "%s is a symlink", path)
	default:
		return "", core.InternalError("pgbouncer: read %q", path).Wrap(err)
	}
}

func driftError(operation, path string, problems []string) error {
	return refuse(operation,
		"undo the edit by hand, or save the panel's Pooler page to replace the file. If an earlier command was interrupted, run that one again",
		"%s differs from what indiepg wrote: %s", path, strings.Join(problems, "; "))
}

func refuse(operation, hint, format string, args ...any) error {
	e := core.NewSafetyError(operation, nil, format, args...)
	e.Err = e.Err.WithHint(hint)
	return e
}
