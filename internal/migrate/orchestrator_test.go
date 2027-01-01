package migrate

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// fakeEngine is a programmable PgEngine test double. Each method consults a
// scripted return value (or per-database value for the count maps) and records
// the calls it received so a test can assert ordering and arguments. The default
// zero value behaves like a reachable, empty server.
type fakeEngine struct {
	steps    []string // calls that arrange who may use a database
	failStep string   // the one of them that fails
	lost     []string // what ObjectsLost answers
	// What ViewContent, CheckLocale and LeftOut answer.
	viewsHere, viewsThere map[string]MatView
	viewsErr, localeErr   error
	inPostgres, templates []string
	inTemplate1           []string
	details               *Details // the same for every database
	detailsErr            error
	checks                []string // what CheckRestore ("dump") and CheckSource were asked
	checkErr              error
	cleanups              int
	targetErr             error
	cleanupErr            error
	mu                    sync.Mutex

	versionErr error
	version    string
	// versionBlocks makes Version block until the context is cancelled, modelling
	// a source that accepts the connection then stalls. It returns ctx.Err().
	versionBlocks bool

	databases []DatabaseSize
	listErr   error
	// exists is the default DatabaseExists answer; existing overrides it per name
	// and is kept up to date by Create/Drop/RenameDatabase.
	exists      bool
	existing    map[string]bool
	existsErr   error
	nonEmpty    bool
	nonEmptyErr error
	createErr   error
	dropErr     error

	dumpInfo          DumpInfo
	dumpErr           error
	globalsErr        error
	globalsRestoreErr error
	// globalsSQL is what DumpGlobals writes (default "-- globals"); the content
	// RestoreGlobals was handed is captured in restoredGlobals.
	globalsSQL string
	// hardenedRoles records the migrated roles passed to the hardening hook.
	hardenedRoles   []string
	restoredGlobals string
	// localGlobals is what DumpGlobals writes for the target.
	localGlobals string
	localNoPw    bool
	// server is what ServerRoles reports.
	server   ServerRoles
	rolesErr error
	// events records globals-replay / hardening order.
	events       []string
	restoreErr   error
	readGrantErr error
	rowCountErr  error
	// rowCounts maps "<conn-tag>:<db>" -> counts so the source and target can be
	// distinguished. connTag is "src" for non-local, "tgt" for local.
	rowCounts map[string]map[string]int64
	// rowCountsByTable is the structured counterpart consulted by RowCountsByTable;
	// when set for a "<conn-tag>:<db>" it takes precedence, letting a test express
	// (schema, name) pairs that would collide if flattened (e.g. "a"/"b.c" vs
	// "a.b"/"c"). When unset, RowCountsByTable derives pairs from rowCounts by
	// splitting each flat key on its first dot (matching the drop-off meta helper).
	rowCountsByTable map[string]map[TableKey]int64

	// versionByTag overrides version per connection tag ("src"/"tgt").
	versionByTag map[string]string
	// owner is what DatabaseOwner reports (default "postgres").
	owner       string
	sizes       map[string]int64
	sizeErr     error
	renameErr   error
	reassignErr error
	// dataDir is what DataDirectory reports ("" skips the data-disk check).
	dataDir string
	// allowed records AllowConnections calls; allowErr makes them fail.
	allowed  []string
	allowErr error
	// snapshotErr makes ExportSnapshot fail (the unfrozen fallback); otherwise a
	// fake snapshot returns snapshotCounts (or the src rowCounts for the db).
	snapshotErr    error
	snapshotCounts map[string]int64
	globalsNoPw    bool

	// oids are the databases' pg_database OIDs (assigned on first sight or on
	// create, carried by a rename); invalid marks a database PostgreSQL flagged
	// invalid, closed one that refuses connections; identityErr makes
	// DatabaseIdentity fail.
	oids        map[string]uint32
	nextOID     uint32
	invalid     map[string]bool
	closed      map[string]bool
	identityErr error
	// shut marks databases that no login may connect to; opened lists what was opened
	// again and what with. cluster is what ClusterID reports, per connection tag.
	shut    map[string]bool
	opened  []string
	opening map[string][]string
	openErr error
	cluster map[string]string
	// restoreHook, when set, replaces Restore's result (e.g. to model pg_restore
	// --create creating the database, or a crash mid-restore).
	restoreHook func(target string, opts RestoreOpts) error
	// onCall, when set, runs (without f.mu held) at the start of every
	// Create/Drop/RenameDatabase, e.g. to snapshot the state a crash at that
	// point would leave behind.
	onCall func(op, name string)

	// recorded calls for assertions.
	renames        [][2]string
	renamedShut    []string // by RenameShut
	reassigned     []string // "db->owner"
	snapshots      []string // databases snapshotted
	dumpOpts       []DumpOpts
	restoreOpts    []RestoreOpts
	createdOwners  []string
	dumps          []string // databases dumped
	restores       []string // target databases restored into
	readGrants     []string // databases granted to the panel read-only role
	created        []string
	dropped        []string
	globalsDump    int
	globalsRestore int
}

func (f *fakeEngine) connTag(c ConnInfo) string {
	if c.Local() {
		return "tgt"
	}
	return "src"
}

func (f *fakeEngine) Version(ctx context.Context, conn ConnInfo) (string, error) {
	if f.versionBlocks {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if v, ok := f.versionByTag[f.connTag(conn)]; ok {
		return v, f.versionErr
	}
	return f.version, f.versionErr
}

func (f *fakeEngine) isExisting(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.existing[name]; ok {
		return v
	}
	return f.exists && !strings.HasPrefix(name, "indiepg_") // no leftovers by default
}

func (f *fakeEngine) setExisting(name string, v bool) {
	if f.existing == nil {
		f.existing = map[string]bool{}
	}
	f.existing[name] = v
}

func (f *fakeEngine) DatabaseSize(ctx context.Context, conn ConnInfo, name string) (int64, error) {
	return f.sizes[name], f.sizeErr
}

func (f *fakeEngine) OpenTo(context.Context, ConnInfo, []string, []string) (open, logins []string, err error) {
	return nil, nil, nil
}

func (f *fakeEngine) DatabaseOwner(ctx context.Context, conn ConnInfo, name string) (string, error) {
	if f.owner == "" {
		return "postgres", nil
	}
	return f.owner, nil
}

func (f *fakeEngine) DataDirectory(ctx context.Context, conn ConnInfo) (string, error) {
	return f.dataDir, nil
}

func (f *fakeEngine) AllowConnections(ctx context.Context, conn ConnInfo, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowed = append(f.allowed, name)
	if f.allowErr == nil {
		delete(f.closed, name)
	}
	return f.allowErr
}

// close makes a database refuse connections.
func (f *fakeEngine) close(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed == nil {
		f.closed = map[string]bool{}
	}
	f.closed[name] = true
}

func (f *fakeEngine) ViewContent(ctx context.Context, conn ConnInfo, database string, here bool) (map[string]MatView, error) {
	if here {
		return f.viewsHere, f.viewsErr
	}
	return f.viewsThere, nil
}
func (f *fakeEngine) FillViews(ctx context.Context, conn ConnInfo, database, dumpPath string) error {
	return nil
}
func (f *fakeEngine) ClosedInDump(ctx context.Context, conn ConnInfo, dumpPath string) ([]string, error) {
	return nil, nil
}
func (f *fakeEngine) DatabaseFacts(ctx context.Context, conn ConnInfo, database string) (*databaseFacts, error) {
	facts := &databaseFacts{}
	facts.DB.Limit = -1
	return facts, nil
}
func (f *fakeEngine) LimitConnections(ctx context.Context, conn ConnInfo, database string, limit int) error {
	return nil
}
func (f *fakeEngine) CreateReplacement(ctx context.Context, conn ConnInfo, original, name, owner string) error {
	return f.CreateDatabase(ctx, conn, name, owner)
}
func (f *fakeEngine) CheckLocale(ctx context.Context, from, tgt ConnInfo, database, _ string) error {
	return f.localeErr
}
func (f *fakeEngine) LeftOut(ctx context.Context, src ConnInfo) (contents, added, templates []string, err error) {
	return f.inPostgres, f.inTemplate1, f.templates, nil
}
func (f *fakeEngine) Details(ctx context.Context, conn ConnInfo, database string) (*Details, error) {
	return f.details, f.detailsErr
}

func (f *fakeEngine) PrepareReplacement(ctx context.Context, conn ConnInfo, original, name string, trusted bool) error {
	return f.access("prepare", original, name)
}

func (f *fakeEngine) OpenReplacement(ctx context.Context, conn ConnInfo, original, name string, held []string, trusted bool) error {
	if err := f.access("open", original, name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.shut, name)
	return nil
}

func (f *fakeEngine) ObjectsLost(ctx context.Context, conn ConnInfo, original, name string) ([]string, error) {
	return f.lost, f.access("lost", original, name)
}

func (f *fakeEngine) LikeNew(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	return len(f.lost) == 0, f.access("lost", name, "template1")
}

func (f *fakeEngine) Relations(context.Context, ConnInfo, string) ([]string, error) { return nil, nil }

func (f *fakeEngine) SetDatabaseOwner(ctx context.Context, conn ConnInfo, name, owner string) error {
	return f.access("owner", name, owner)
}

// access notes a step that arranges who may use a database.
func (f *fakeEngine) access(step, a, b string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, step+" "+a+" "+b)
	if step == f.failStep {
		return core.ExecError("refused").WithDetail("stderr", "ERROR: "+step+" refused")
	}
	return nil
}

func (f *fakeEngine) RenameDatabase(ctx context.Context, conn ConnInfo, from, to string) error {
	if f.onCall != nil {
		f.onCall("rename", from)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renames = append(f.renames, [2]string{from, to})
	if f.renameErr != nil {
		return f.renameErr
	}
	f.moveLocked(from, to)
	return nil
}

// moveLocked gives a database another name. f.mu held.
func (f *fakeEngine) moveLocked(from, to string) {
	oid := f.oidLocked(from)
	f.setExisting(from, false)
	f.setExisting(to, true)
	delete(f.oids, from)
	f.oids[to] = oid
	for _, state := range []map[string]bool{f.closed, f.shut, f.invalid} {
		if state[from] {
			delete(state, from)
			state[to] = true
		}
	}
}

func (f *fakeEngine) ClusterID(ctx context.Context, conn ConnInfo) (string, error) {
	if id, ok := f.cluster[f.connTag(conn)]; ok {
		return id, nil
	}
	return f.connTag(conn) + "/1", nil
}

func (f *fakeEngine) DatabaseByOID(ctx context.Context, conn ConnInfo, oid uint32) (string, DBIdentity, error) {
	f.mu.Lock()
	name := ""
	for n, o := range f.oids {
		if o == oid && f.existing[n] {
			name = n
		}
	}
	f.mu.Unlock()
	if name == "" {
		return "", DBIdentity{}, f.identityErr
	}
	id, err := f.DatabaseIdentity(ctx, conn, name)
	return name, id, err
}

// RenameExact shows in created under which name an import's own database ended up, and in
// renames what was done to the others.
func (f *fakeEngine) RenameShut(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error {
	f.mu.Lock()
	f.renamedShut = append(f.renamedShut, to)
	f.mu.Unlock()
	return f.RenameExact(ctx, conn, from, to, oid)
}

func (f *fakeEngine) RenameExact(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error {
	if !importDBRE.MatchString(from) {
		f.mu.Lock()
		now := f.oidLocked(from)
		f.mu.Unlock()
		if now != oid {
			f.renames = append(f.renames, [2]string{from, to})
			return core.ExecError("this is another database")
		}
		return f.RenameDatabase(ctx, conn, from, to)
	}
	if f.onCall != nil {
		f.onCall("name", to)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.existing[to] || f.oidLocked(from) != oid {
		return core.ExecError("database exists or is another one")
	}
	f.moveLocked(from, to)
	for i, name := range f.created {
		if name == from {
			f.created[i] = to
		}
	}
	return nil
}

func (f *fakeEngine) DropExact(ctx context.Context, conn ConnInfo, name string, oid uint32) error {
	f.mu.Lock()
	now := f.oidLocked(name)
	f.mu.Unlock()
	if now != oid {
		return core.ConflictError("not the database this import created")
	}
	return f.DropDatabase(ctx, conn, name)
}

func (f *fakeEngine) CloseDatabase(ctx context.Context, conn ConnInfo, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shut == nil {
		f.shut = map[string]bool{}
	}
	f.shut[name] = true
	return nil
}

func (f *fakeEngine) OpenDatabase(ctx context.Context, conn ConnInfo, name string, access []string) error {
	if f.onCall != nil {
		f.onCall("open", name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return f.openErr
	}
	if f.opening == nil {
		f.opening = map[string][]string{}
	}
	delete(f.shut, name)
	f.opened, f.opening[name] = append(f.opened, name), access
	return nil
}

// oidLocked returns name's OID, assigning a fresh one on first sight. f.mu held.
func (f *fakeEngine) oidLocked(name string) uint32 {
	if f.oids == nil {
		f.oids = map[string]uint32{}
	}
	if oid, ok := f.oids[name]; ok {
		return oid
	}
	if f.nextOID == 0 {
		f.nextOID = 16384
	}
	f.nextOID++
	f.oids[name] = f.nextOID
	return f.nextOID
}

func (f *fakeEngine) DatabaseIdentity(ctx context.Context, conn ConnInfo, name string) (DBIdentity, error) {
	if f.identityErr != nil {
		return DBIdentity{}, f.identityErr
	}
	if !f.isExisting(name) {
		return DBIdentity{}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return DBIdentity{Exists: true, OID: f.oidLocked(name), Valid: !f.invalid[name], Closed: f.closed[name], Open: !f.shut[name]}, nil
}

func (f *fakeEngine) Access(ctx context.Context, conn ConnInfo, database string) (access, error) {
	return access{Owner: "app", Tables: 1}, nil
}

func (f *fakeEngine) ReassignRestoredObjects(ctx context.Context, conn ConnInfo, database, owner string) error {
	f.mu.Lock()
	f.reassigned = append(f.reassigned, database+"->"+owner)
	f.mu.Unlock()
	return f.reassignErr
}

type fakeSnapshot struct {
	counts map[string]int64
	closed *bool
}

func (s fakeSnapshot) ID() string { return "00000003-0000001B-1" }
func (s fakeSnapshot) RowCounts(ctx context.Context) (map[string]int64, error) {
	return s.counts, nil
}
func (s fakeSnapshot) Close() { *s.closed = true }

func (f *fakeEngine) ExportSnapshot(ctx context.Context, conn ConnInfo, database string) (Snapshot, error) {
	f.mu.Lock()
	f.snapshots = append(f.snapshots, database)
	f.mu.Unlock()
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	counts := f.snapshotCounts
	if counts == nil {
		counts, _ = f.RowCounts(ctx, conn, database)
	}
	closed := false
	return fakeSnapshot{counts: counts, closed: &closed}, nil
}

func (f *fakeEngine) ListDatabases(ctx context.Context, conn ConnInfo) ([]DatabaseSize, error) {
	return f.databases, f.listErr
}

func (f *fakeEngine) DatabaseExists(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	return f.isExisting(name), f.existsErr
}

func (f *fakeEngine) DatabaseNonEmpty(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	return f.nonEmpty, f.nonEmptyErr
}

func (f *fakeEngine) CreateDatabase(ctx context.Context, conn ConnInfo, name, owner string) error {
	if f.onCall != nil {
		f.onCall("create", name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, name)
	f.createdOwners = append(f.createdOwners, owner)
	if f.createErr == nil {
		f.setExisting(name, true)
		delete(f.oids, name)
		f.oidLocked(name)
	}
	return f.createErr
}

func (f *fakeEngine) DropDatabase(ctx context.Context, conn ConnInfo, name string) error {
	if f.onCall != nil {
		f.onCall("drop", name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropped = append(f.dropped, name)
	if f.dropErr == nil {
		f.setExisting(name, false)
		delete(f.oids, name)
	}
	return f.dropErr
}

func (f *fakeEngine) Dump(ctx context.Context, conn ConnInfo, database, outPath string, opts DumpOpts) (DumpInfo, error) {
	f.mu.Lock()
	f.dumps = append(f.dumps, database)
	f.dumpOpts = append(f.dumpOpts, opts)
	f.mu.Unlock()
	if f.dumpErr != nil {
		return DumpInfo{}, f.dumpErr
	}
	info := f.dumpInfo
	info.Database = database
	info.Path = outPath
	// Write a tiny file so the export path's os.ReadFile succeeds and the
	// checksum is deterministic when the test does not set one explicitly.
	if outPath != "" {
		_ = writeFakeDump(outPath)
	}
	return info, nil
}

func (f *fakeEngine) DumpGlobals(ctx context.Context, conn ConnInfo, outPath string) (GlobalsDump, error) {
	f.mu.Lock()
	f.globalsDump++
	f.mu.Unlock()
	if f.globalsErr != nil {
		return GlobalsDump{}, f.globalsErr
	}
	if conn.Local() {
		if err := os.WriteFile(outPath, []byte(f.localGlobals), 0o600); err != nil {
			return GlobalsDump{}, err
		}
		return GlobalsDump{NoRolePasswords: f.localNoPw}, nil
	}
	// Write a tiny file so RestoreGlobals' real engine os.ReadFile would succeed;
	// the orchestrator only passes the path along so this is belt-and-suspenders.
	if outPath != "" {
		sql := f.globalsSQL
		if sql == "" {
			sql = "-- globals"
		}
		_ = os.WriteFile(outPath, []byte(sql), 0o600)
	}
	return GlobalsDump{NoRolePasswords: f.globalsNoPw}, nil
}

func (f *fakeEngine) RestoreGlobals(ctx context.Context, conn ConnInfo, path string) error {
	data, _ := os.ReadFile(path)
	f.mu.Lock()
	f.globalsRestore++
	f.restoredGlobals += string(data)
	f.events = append(f.events, "restore-globals")
	f.mu.Unlock()
	return f.globalsRestoreErr
}

func (f *fakeEngine) ServerRoles(ctx context.Context, conn ConnInfo) (ServerRoles, error) {
	return f.server, f.rolesErr
}

// hardener returns a panel-role hardening hook that records its call on f.
func (f *fakeEngine) hardener(err error) func(context.Context, []string) error {
	return func(_ context.Context, roles []string) error {
		f.mu.Lock()
		f.events = append(f.events, "harden")
		f.hardenedRoles = roles
		f.mu.Unlock()
		return err
	}
}

func (f *fakeEngine) Restore(ctx context.Context, conn ConnInfo, dumpPath, targetDatabase string, opts RestoreOpts) error {
	f.mu.Lock()
	f.restores = append(f.restores, targetDatabase)
	f.restoreOpts = append(f.restoreOpts, opts)
	hook := f.restoreHook
	f.mu.Unlock()
	if hook != nil {
		return hook(targetDatabase, opts)
	}
	if f.restoreErr == nil && opts.Create {
		return f.createFrom(opts)
	}
	return f.restoreErr
}

// createFrom does what a restore that creates the database does first.
func (f *fakeEngine) createFrom(opts RestoreOpts) error {
	if f.onCall != nil {
		f.onCall("create", opts.CreateAs)
	}
	f.mu.Lock()
	f.setExisting(opts.CreateAs, true)
	f.oidLocked(opts.CreateAs)
	f.mu.Unlock()
	return opts.OnCreated(context.Background())
}

func (f *fakeEngine) CheckRestore(ctx context.Context, conn ConnInfo, dumpPath string, opts RestoreOpts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks = append(f.checks, "dump")
	return f.checkErr
}

func (f *fakeEngine) CheckSource(ctx context.Context, src, tgt ConnInfo, workDir, scratch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks = append(f.checks, src.Database)
	return f.checkErr
}

func (f *fakeEngine) CleanupRestores(ctx context.Context, conn ConnInfo) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanups++
	return f.cleanupErr
}

func (f *fakeEngine) GrantPanelReadAccess(ctx context.Context, conn ConnInfo, database string) error {
	f.mu.Lock()
	f.readGrants = append(f.readGrants, database)
	f.mu.Unlock()
	return f.readGrantErr
}

func (f *fakeEngine) RowCounts(ctx context.Context, conn ConnInfo, database string) (map[string]int64, error) {
	if f.rowCountErr != nil {
		return nil, f.rowCountErr
	}
	if f.rowCounts == nil {
		return map[string]int64{}, nil
	}
	key := f.connTag(conn) + ":" + database
	if m, ok := f.rowCounts[key]; ok {
		return m, nil
	}
	return map[string]int64{}, nil
}

func (f *fakeEngine) CheckTarget(context.Context, ConnInfo) error { return f.targetErr }

func (f *fakeEngine) CountTarget(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error) {
	return f.RowCountsByTable(ctx, conn, database)
}

func (f *fakeEngine) RowCountsByTable(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error) {
	if f.rowCountErr != nil {
		return nil, f.rowCountErr
	}
	key := f.connTag(conn) + ":" + database
	if f.rowCountsByTable != nil {
		if m, ok := f.rowCountsByTable[key]; ok {
			return m, nil
		}
	}
	// Fall back to deriving structured pairs from the flat rowCounts map, splitting
	// each key on its first dot exactly like the drop-off meta helper (splitKey).
	out := map[TableKey]int64{}
	if f.rowCounts != nil {
		if m, ok := f.rowCounts[key]; ok {
			for k, n := range m {
				schema, name := splitKey(k)
				out[TableKey{Schema: schema, Name: name}] = n
			}
		}
	}
	return out, nil
}

func writeFakeDump(path string) error {
	return os.WriteFile(path, []byte("PGDMP-fake"), 0o600)
}

// fakeRecorder captures the orchestrator's progress sink for assertions.
type fakeRecorder struct {
	mu        sync.Mutex
	stages    []stageCall
	progress  []progressCall
	failed    error
	failCount int
	succeeded bool
	srcCounts map[string]int64
	tgtCounts map[string]int64

	stageErr error
}

type stageCall struct {
	status Status
	phase  Phase
}

type progressCall struct {
	done, total, bytes int64
}

func (r *fakeRecorder) Stage(ctx context.Context, status Status, phase Phase) error {
	r.mu.Lock()
	r.stages = append(r.stages, stageCall{status, phase})
	r.mu.Unlock()
	return r.stageErr
}

func (r *fakeRecorder) Progress(ctx context.Context, done, total, bytesTotal int64) error {
	r.mu.Lock()
	r.progress = append(r.progress, progressCall{done, total, bytesTotal})
	r.mu.Unlock()
	return nil
}

func (r *fakeRecorder) Fail(ctx context.Context, cause error) error {
	r.mu.Lock()
	r.failed = cause
	r.failCount++
	r.mu.Unlock()
	return nil
}

func (r *fakeRecorder) Succeed(ctx context.Context, src, tgt map[string]int64) error {
	r.mu.Lock()
	r.succeeded = true
	r.srcCounts = src
	r.tgtCounts = tgt
	r.mu.Unlock()
	return nil
}

func (r *fakeRecorder) phases() []Phase {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Phase, 0, len(r.stages))
	for _, s := range r.stages {
		out = append(out, s.phase)
	}
	return out
}

// srcConn is a remote (non-local) source.
func srcConn(db string) ConnInfo {
	return ConnInfo{Host: "10.0.0.9", Port: "5432", User: "app", Password: "s3cr3t", Database: db}
}

// tgtConn is the local target.
func tgtConn() ConnInfo {
	return ConnInfo{Host: "/var/run/postgresql", Port: "5432"}
}

func newOrch(t *testing.T, eng PgEngine, svc *Service, os ObjectStore) *Orchestrator {
	t.Helper()
	o := NewOrchestrator(eng, svc, os, t.TempDir(), core.Discard())
	if fe, ok := eng.(*fakeEngine); ok {
		o.SetPanelRoleHardener(fe.hardener(nil))
	}
	return o
}

// ---------------------------------------------------------------------------
// Direct single-db
// ---------------------------------------------------------------------------

func TestDirect_single_happyPath(t *testing.T) {
	eng := &fakeEngine{
		dumpInfo: DumpInfo{SizeBytes: 1234, Checksum: "abc"},
		rowCounts: map[string]map[string]int64{
			"src:appdb":  {"public.users": 3},
			"tgt:appdb2": {"public.users": 3},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb2"}
	require.NoError(t, o.Direct(context.Background(), job, rec))

	require.True(t, rec.succeeded)
	require.Nil(t, rec.failed)
	require.Equal(t, []string{"appdb"}, eng.dumps)
	require.Equal(t, []string{"appdb2"}, eng.restores)
	require.Equal(t, []string{"appdb2"}, eng.readGrants)
	require.Equal(t, []Phase{PhaseValidating, PhaseDumping, PhaseRestoring, PhaseVerifying}, rec.phases())
	require.Equal(t, map[string]int64{"public.users": 3}, rec.srcCounts)
}

func TestDirect_single_sourceUnreachable(t *testing.T) {
	eng := &fakeEngine{versionErr: core.ExecError("connection refused")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Equal(t, 1, rec.failCount)
	require.False(t, rec.succeeded)
	require.Empty(t, eng.dumps, "must not dump when source is unreachable")
	// The redacted source summary must not leak the password.
	require.NotContains(t, err.Error(), "s3cr3t")
}

// A source that accepts the connection then stalls (Version never returns) must
// not hang the orchestrator: the bounded worker context (modelled here by a
// short deadline) expires, the job fails promptly with the context error, and no
// dump is ever taken. Without the worker-level timeout this test would block to
// the package test timeout.
func TestDirect_single_stalledSourceFailsAtDeadline(t *testing.T) {
	eng := &fakeEngine{versionBlocks: true}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- o.Direct(ctx, Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, rec.failCount)
		require.False(t, rec.succeeded)
		require.Empty(t, eng.dumps, "must not dump a stalled source")
	case <-time.After(5 * time.Second):
		t.Fatal("Direct hung past the source deadline instead of failing")
	}
}

func TestDirect_single_nonEmptyTargetWithoutOverwrite(t *testing.T) {
	eng := &fakeEngine{nonEmpty: true}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: false}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))
	se, ok := err.(*core.SafetyError)
	require.True(t, ok, "must be a typed SafetyError so the UI can prompt")
	require.Equal(t, "appdb", se.Expected)
	require.Equal(t, 1, rec.failCount)
	require.Empty(t, eng.dumps)
}

// Overwrite swaps instead of dropping first: the original is renamed aside, a
// fresh database with the SAME owner is created, the restored objects are handed
// to that owner, and only after verification is the original dropped.
func TestDirect_single_overwriteSwapsAndKeepsOwner(t *testing.T) {
	eng := &fakeEngine{
		existing: map[string]bool{"appdb": true},
		owner:    "app",
		nonEmpty: true, // ignored because Overwrite short-circuits the gate
		dumpInfo: DumpInfo{SizeBytes: 1},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	require.NoError(t, o.Direct(context.Background(), job, rec))
	require.Equal(t, [][2]string{{"appdb", ReplacedName("appdb")}}, eng.renames)
	require.Equal(t, []string{"appdb"}, eng.created)
	require.Equal(t, []string{"app"}, eng.createdOwners, "the replacement keeps the original's owner")
	require.Equal(t, []string{ReplacedName("appdb")}, eng.dropped, "the original is dropped only after verification")
	require.Equal(t, []string{"prepare " + ReplacedName("appdb") + " appdb", "open " + ReplacedName("appdb") + " appdb"}, eng.steps)
	require.True(t, eng.restoreOpts[0].NoOwner)
	require.False(t, eng.restoreOpts[0].Clean)
}

// A restore that fails after the original was moved aside puts it back: the
// partial copy is dropped and the original renamed to its name again.
func TestDirect_single_overwriteRestoreFailurePutsOriginalBack(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, dumpInfo: DumpInfo{SizeBytes: 1}, restoreErr: core.ExecError("pg_restore error: boom")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.Equal(t, []string{"appdb"}, eng.dropped, "only the partial copy is dropped")
	require.Equal(t, [][2]string{{"appdb", ReplacedName("appdb")}, {ReplacedName("appdb"), "appdb"}}, eng.renames)
	require.Contains(t, err.Error(), "put back unchanged")
	require.True(t, eng.isExisting("appdb"))
	require.False(t, eng.isExisting(ReplacedName("appdb")))
}

// Who may use the database is part of what an import has to get right: when it
// can't be arranged, the original comes back and the reason is shown.
func TestDirect_single_accessFailurePutsOriginalBack(t *testing.T) {
	for _, tc := range []struct {
		step               string
		trusted, overwrite bool
	}{{"prepare", false, true}, {"open", false, true}, {"owner", true, true}, {"lost", true, false}} {
		t.Run(tc.step, func(t *testing.T) {
			eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app", dumpInfo: DumpInfo{SizeBytes: 1}, failStep: tc.step}
			o := newOrch(t, eng, nil, nil)
			o.SetTrustedSource(tc.trusted)
			job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: tc.overwrite}
			err := o.Direct(context.Background(), job, &fakeRecorder{})
			require.ErrorContains(t, err, "put back unchanged")
			var ce *core.Error
			require.ErrorAs(t, err, &ce)
			require.Equal(t, "ERROR: "+tc.step+" refused", ce.Details["stderr"])
			require.Equal(t, []string{"appdb"}, eng.dropped, "only the new database is dropped")
			require.True(t, eng.isExisting("appdb"))
		})
	}
}

// A restore with superuser rights gets a new database that belongs to postgres,
// even when the target exists and is empty. The owner gets it afterwards.
func TestDirect_single_trustedNeverRestoresInPlace(t *testing.T) {
	aside := ReplacedName("appdb")
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app", dumpInfo: DumpInfo{SizeBytes: 1}}
	o := newOrch(t, eng, nil, nil)
	o.SetTrustedSource(true)
	require.NoError(t, o.Direct(context.Background(), job, &fakeRecorder{}))
	require.Equal(t, []string{""}, eng.createdOwners)
	require.Equal(t, []string{"lost " + aside + " appdb", "prepare " + aside + " appdb", "owner appdb app", "open " + aside + " appdb"}, eng.steps)

	eng = &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app", dumpInfo: DumpInfo{SizeBytes: 1},
		lost: []string{"function a()", "function b()", "function c()", "function d()", "function e()", "function f()", "function g()"}}
	o = newOrch(t, eng, nil, nil)
	o.SetTrustedSource(true)
	err := o.Direct(context.Background(), job, &fakeRecorder{})
	require.ErrorContains(t, err, "function e(), 2 more, and a dump marked as trusted")
	require.ErrorContains(t, err, "put back unchanged")
	require.Empty(t, eng.restoreOpts, "nothing is restored")
}

// A verification mismatch is also rolled back for an overwrite.
func TestDirect_single_overwriteVerifyFailurePutsOriginalBack(t *testing.T) {
	eng := &fakeEngine{
		existing:  map[string]bool{"appdb": true},
		dumpInfo:  DumpInfo{SizeBytes: 1},
		rowCounts: map[string]map[string]int64{"src:appdb": {"public.t": 5}, "tgt:appdb": {"public.t": 4}},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	require.Error(t, o.Direct(context.Background(), job, rec))
	require.Equal(t, []string{"appdb"}, eng.dropped)
	require.Equal(t, ReplacedName("appdb"), eng.renames[1][0])
}

// A leftover from an interrupted overwrite is never clobbered: nothing changes.
func TestDirect_single_overwriteRefusesWhenLeftoverExists(t *testing.T) {
	eng := &fakeEngine{exists: true, existing: map[string]bool{ReplacedName("appdb"): true}, dumpInfo: DumpInfo{SizeBytes: 1}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Empty(t, eng.renames)
	require.Empty(t, eng.dropped)
}

// Non-overwrite into a database this import created: a failed restore drops it
// again so a retry starts clean.
func TestDirect_single_restoreFailureDropsCreatedTarget(t *testing.T) {
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}, restoreErr: core.ExecError("pg_restore error: boom")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "newdb"}, rec)
	require.Error(t, err)
	require.Equal(t, []string{"newdb"}, eng.created)
	require.Equal(t, []string{"newdb"}, eng.dropped)
}

// A pre-existing (empty) target that was not overwritten is never dropped.
func TestDirect_single_restoreFailureKeepsPreExistingTarget(t *testing.T) {
	eng := &fakeEngine{exists: true, lost: []string{"function public.f()"}, dumpInfo: DumpInfo{SizeBytes: 1}, restoreErr: core.ExecError("pg_restore error: boom")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Empty(t, eng.created)
	require.Empty(t, eng.dropped)
	require.Contains(t, err.Error(), "part of the import can be in it")
}

func TestDirect_single_dumpFails(t *testing.T) {
	eng := &fakeEngine{dumpErr: core.ExecError("pg_dump boom")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Empty(t, eng.restores, "must not restore when the dump failed")
	require.Equal(t, 1, rec.failCount)
}

func TestDirect_single_restoreFatal(t *testing.T) {
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}, restoreErr: core.ExecError("pg_restore error: relation exists")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.False(t, rec.succeeded)
}

func TestDirect_single_rowMismatch(t *testing.T) {
	eng := &fakeEngine{
		dumpInfo: DumpInfo{SizeBytes: 1},
		rowCounts: map[string]map[string]int64{
			"src:appdb": {"public.users": 10},
			"tgt:appdb": {"public.users": 7},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
	require.False(t, rec.succeeded)
	require.Contains(t, err.Error(), "verification failed")
}

func TestDirect_unsupportedMode(t *testing.T) {
	rec := &fakeRecorder{}
	o := newOrch(t, &fakeEngine{}, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: Mode("bogus")}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Equal(t, 1, rec.failCount)
}

// ---------------------------------------------------------------------------
// Direct cluster
// ---------------------------------------------------------------------------

func TestDirect_cluster_happyPath(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb", SizeBytes: 10}, {Name: "analytics", SizeBytes: 20}},
		dumpInfo:  DumpInfo{SizeBytes: 5},
		rowCounts: map[string]map[string]int64{
			"src:appdb":     {"public.a": 1},
			"tgt:appdb":     {"public.a": 1},
			"src:analytics": {"public.b": 2},
			"tgt:analytics": {"public.b": 2},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)

	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec))
	require.True(t, rec.succeeded)
	require.Equal(t, 2, eng.globalsDump, "the roles of both servers are compared")
	require.Equal(t, 1, eng.globalsRestore, "globals must be replayed into the target exactly once")
	require.Equal(t, []string{"appdb", "analytics"}, eng.dumps)
	// Per-db restores all target the maintenance db with --create.
	require.Equal(t, []string{"postgres", "postgres"}, eng.restores)
	require.Equal(t, []string{"appdb", "analytics"}, eng.readGrants)
	// Merged counts are namespaced by database.
	require.Equal(t, int64(1), rec.srcCounts["appdb.public.a"])
	require.Equal(t, int64(2), rec.tgtCounts["analytics.public.b"])
}

func TestDirect_cluster_overwriteSwapsEachDB(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb"}, {Name: "analytics"}},
		dumpInfo:  DumpInfo{SizeBytes: 1},
		existing:  map[string]bool{"appdb": true, "analytics": true},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, rec))
	require.Equal(t, [][2]string{{"appdb", ReplacedName("appdb")}, {"analytics", ReplacedName("analytics")}}, eng.renames)
	require.Equal(t, []string{ReplacedName("appdb"), ReplacedName("analytics")}, eng.dropped,
		"each original is dropped only after its copy verified")
	for _, ro := range eng.restoreOpts {
		require.True(t, ro.Create)
		require.False(t, ro.NoOwner, "cluster restores keep the source ownership")
	}
}

// TestDirect_cluster_excludedDatabaseUntouched is the P2-3 regression: a database
// named in ExcludeDatabases must be neither dumped, dropped, nor restored — even
// with overwrite on — and must not appear in the verified counts.
func TestDirect_cluster_excludedDatabaseUntouched(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb"}, {Name: "analytics"}},
		dumpInfo:  DumpInfo{SizeBytes: 1},
		rowCounts: map[string]map[string]int64{
			"src:analytics": {"public.b": 2},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	eng.existing = map[string]bool{"appdb": true, "analytics": true}
	job := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true, ExcludeDatabases: []string{"analytics"}}
	require.NoError(t, o.Direct(context.Background(), job, rec))
	require.Equal(t, []string{"appdb"}, eng.dumps)
	require.Equal(t, []string{ReplacedName("appdb")}, eng.dropped, "an excluded database must never be dropped")
	require.Equal(t, []string{"postgres"}, eng.restores)
	require.Equal(t, []string{"appdb"}, eng.readGrants)
	require.NotContains(t, rec.srcCounts, "analytics.public.b")
	require.Equal(t, progressCall{0, 1, 0}, rec.progress[0], "progress total counts only included databases")
}

func TestDirect_cluster_globalsFail(t *testing.T) {
	eng := &fakeEngine{
		databases:  []DatabaseSize{{Name: "appdb"}},
		globalsErr: core.ExecError("pg_dumpall boom"),
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	require.Error(t, err)
	require.Empty(t, eng.dumps, "must not dump databases if globals failed")
	require.Equal(t, 1, rec.failCount)
}

// A role that is here already stops the import before anything is written, also when the
// databases may be replaced, unless the operator chose to use it.
func TestDirect_cluster_existingRoleStopsTheImport(t *testing.T) {
	const globals = "CREATE ROLE app;\nALTER ROLE app WITH LOGIN PASSWORD 'x';\nCREATE ROLE postgres;\nCREATE ROLE fresh;\n"
	for _, overwrite := range []bool{false, true} {
		eng := &fakeEngine{
			databases:    []DatabaseSize{{Name: "appdb"}},
			globalsSQL:   globals,
			localGlobals: "CREATE ROLE app;\nALTER ROLE app WITH LOGIN PASSWORD 'y';\n",
			server:       ServerRoles{Roles: map[string]roleUse{"postgres": {Admin: true}, "app": {Owns: []string{"shop"}}}},
		}
		job := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: overwrite}
		rec := &fakeRecorder{}
		err := newOrch(t, eng, nil, nil).Direct(context.Background(), job, rec)
		require.Equal(t, core.CodeConflict, core.CodeOf(err))
		require.Contains(t, err.Error(), `1 role(s) of the source already exist on this server, nothing was changed: "app" (another password`)
		require.Contains(t, err.Error(), `owns here "shop"`)
		require.NotContains(t, err.Error(), "'x'")
		require.Zero(t, eng.globalsRestore)
		require.Empty(t, eng.dumps)
		require.Equal(t, 1, rec.failCount)

		job.ExistingRoles = []string{"app"}
		require.NoError(t, newOrch(t, eng, nil, nil).Direct(context.Background(), job, &fakeRecorder{}))
		require.NotContains(t, eng.restoredGlobals, "app")
		require.Contains(t, eng.restoredGlobals, `CREATE ROLE "fresh";`)
		require.Equal(t, []string{"fresh"}, eng.hardenedRoles)
	}
}

// TestDirect_cluster_hardenerAdoptsMigratedRoles: the source's own grant of a
// migrated role to the panel admin role is still filtered out, and the hook is
// handed the roles the replay created so it can grant them to the panel admin
// the way the panel's own role creation does (PG16+ needs ADMIN OPTION).
func TestDirect_cluster_hardenerAdoptsMigratedRoles(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb"}},
		dumpInfo:  DumpInfo{SizeBytes: 1},
		globalsSQL: "CREATE ROLE postgres;\nCREATE ROLE app;\nCREATE ROLE \"Other\";\n" +
			"GRANT app TO indiepg_admin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE GRANTED BY postgres;\n",
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec))
	require.NotContains(t, eng.restoredGlobals, "indiepg_admin", "source-supplied grants to panel roles stay filtered")
	require.Equal(t, []string{"app", "Other"}, eng.hardenedRoles)
}

func TestDirect_cluster_hardeningFailureFails(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	o.SetPanelRoleHardener(eng.hardener(core.ExecError("boom")))
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	require.Error(t, err)
	require.Empty(t, eng.dumps, "no database is moved when panel roles could not be re-hardened")
}

func TestDirect_cluster_requiresHardener(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}}
	rec := &fakeRecorder{}
	o := NewOrchestrator(eng, nil, nil, t.TempDir(), core.Discard())
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	require.Error(t, err)
	require.Zero(t, eng.globalsRestore, "cluster mode refuses to replay globals without a hardening hook")
}

func TestDirect_cluster_globalsRestoreFail(t *testing.T) {
	eng := &fakeEngine{
		databases:         []DatabaseSize{{Name: "appdb"}},
		globalsRestoreErr: core.ExecError("psql globals error: boom"),
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Empty(t, eng.dumps, "must not dump databases if globals replay failed")
	require.Equal(t, 1, rec.failCount)
}

func TestDirect_cluster_listFail(t *testing.T) {
	eng := &fakeEngine{listErr: core.ExecError("cannot list")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	require.Error(t, err)
	require.Equal(t, 0, eng.globalsDump)
}

// ---------------------------------------------------------------------------
// ssh-less ExportToSession (SOURCE side)
// ---------------------------------------------------------------------------

func newSessionSvc(t *testing.T) (*Service, *fakeObjectStore) {
	t.Helper()
	fs := newFakeStore()
	return NewService(fs, exec.NewFakeRunner(), core.Discard()), fs
}

func TestExportToSession_happyPath(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)

	eng := &fakeEngine{
		dumpInfo: DumpInfo{SizeBytes: 9, Checksum: "deadbeef"},
		rowCounts: map[string]map[string]int64{
			"src:appdb": {"public.users": 4},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)

	require.NoError(t, o.ExportToSession(context.Background(), sess, srcConn("appdb"), rec))

	// Session advanced to exported with dump metadata recorded.
	require.Equal(t, StatusExported, sess.Status)
	require.Equal(t, DumpKey(sess.Code), sess.DumpKey)
	require.NotEmpty(t, sess.DumpChecksum)
	require.Equal(t, map[string]int64{"public.users": 4}, sess.SourceRowCounts)
	// Dump uploaded to S3 under the dump key.
	_, ok := fs.objects[DumpKey(sess.Code)]
	require.True(t, ok, "dump must be uploaded to the object store")
	require.True(t, rec.succeeded)
	require.Contains(t, rec.phases(), PhaseUploading)
}

func TestExportToSession_noS3(t *testing.T) {
	eng := &fakeEngine{}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil) // no svc/os
	err := o.ExportToSession(context.Background(), &MigrationSession{Code: "ABCDEF", Database: "appdb", Status: StatusWaiting, ExpiresAt: time.Now().Add(time.Hour)}, srcConn("appdb"), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Equal(t, 1, rec.failCount)
}

func TestExportToSession_notWaiting(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)
	sess.Status = StatusExported // not waiting -> ValidateForExport rejects

	eng := &fakeEngine{}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err = o.ExportToSession(context.Background(), sess, srcConn("appdb"), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Empty(t, eng.dumps)
}

func TestExportToSession_dumpFails(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)

	eng := &fakeEngine{dumpErr: core.ExecError("dump boom")}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err = o.ExportToSession(context.Background(), sess, srcConn("appdb"), rec)
	require.Error(t, err)
	require.Equal(t, 1, rec.failCount)
	// No dump uploaded.
	_, ok := fs.objects[DumpKey(sess.Code)]
	require.False(t, ok)
	// The cross-panel session must be moved to failed (not left stuck in
	// "exporting") so the other panel observes the failure.
	require.Equal(t, StatusFailed, sess.Status)
	require.NotEmpty(t, sess.Error)
	// The session must be readable as failed through the service too.
	reloaded, gerr := svc.GetSession(context.Background(), sess.Code)
	require.NoError(t, gerr)
	require.Equal(t, StatusFailed, reloaded.Status)
}

func TestExportToSession_dumpTooLargeRefusedBeforeUpload(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)

	// A dump whose size exceeds the in-memory ceiling must be refused BEFORE it is
	// read into RAM and uploaded, so the single binary cannot OOM mid-migration.
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 2 * MaxSessionDumpBytes, Checksum: "deadbeef"}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)

	err = o.ExportToSession(context.Background(), sess, srcConn("appdb"), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Contains(t, err.Error(), "direct-pull")
	// Nothing was uploaded — the guard fired before the ReadFile/PutObject.
	_, ok := fs.objects[DumpKey(sess.Code)]
	require.False(t, ok, "an oversized dump must never be uploaded")
	require.NotContains(t, rec.phases(), PhaseUploading, "must not reach the uploading phase")
	// The cross-panel session is moved to failed, not left stuck in "exporting".
	require.Equal(t, StatusFailed, sess.Status)
	require.NotEmpty(t, sess.Error)
}

// ---------------------------------------------------------------------------
// ssh-less ImportFromSession (TARGET side)
// ---------------------------------------------------------------------------

// exportedSession builds a session in the exported state with a dump uploaded to
// fs, returning the session and the source counts that were recorded.
func exportedSession(t *testing.T, svc *Service, fs *fakeObjectStore, srcCounts map[string]int64) *MigrationSession {
	t.Helper()
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)
	dump := []byte("PGDMP-import")
	require.NoError(t, fs.PutObject(context.Background(), DumpKey(sess.Code), dump))
	sess.DumpKey = DumpKey(sess.Code)
	sess.DumpSize = int64(len(dump))
	sess.DumpChecksum = sha256Hex(dump)
	sess.SourceRowCounts = srcCounts
	require.NoError(t, svc.Transition(context.Background(), sess, StatusExporting))
	require.NoError(t, svc.Transition(context.Background(), sess, StatusExported))
	return sess
}

func TestImportFromSession_happyPath(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{"public.users": 4})

	eng := &fakeEngine{
		exists: false,
		rowCounts: map[string]map[string]int64{
			"tgt:appdb": {"public.users": 4},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)

	require.NoError(t, o.ImportFromSession(context.Background(), sess, tgtConn(), rec))
	require.Equal(t, StatusCompleted, sess.Status)
	require.Equal(t, map[string]int64{"public.users": 4}, sess.TargetRowCounts)
	require.Equal(t, []string{"appdb"}, eng.created, "fresh db must be created when absent")
	require.Equal(t, []string{"appdb"}, eng.restores)
	require.Equal(t, []string{"appdb"}, eng.readGrants)
	require.True(t, rec.succeeded)
	require.Contains(t, rec.phases(), PhaseDownloading)
	// P2-8: the plaintext dump is deleted from the shared bucket once the import is
	// verified; the small session document stays so the source panel can still see
	// "completed" (the expiry sweep removes it later).
	require.NotContains(t, fs.objects, DumpKey(sess.Code), "a verified import must delete the dump from S3")
	require.Contains(t, fs.objects, SessionKey(sess.Code))
}

func TestImportFromSession_noS3(t *testing.T) {
	o := newOrch(t, &fakeEngine{}, nil, nil)
	rec := &fakeRecorder{}
	err := o.ImportFromSession(context.Background(), &MigrationSession{Code: "ABCDEF"}, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestImportFromSession_checksumMismatch(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{"public.users": 4})
	// Corrupt the stored dump after the session recorded the original checksum.
	require.NoError(t, fs.PutObject(context.Background(), sess.DumpKey, []byte("CORRUPT")))

	eng := &fakeEngine{}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Contains(t, err.Error(), "checksum mismatch")
	require.Empty(t, eng.restores, "must not restore a corrupt dump")
	require.Equal(t, StatusFailed, sess.Status, "a checksum mismatch after import started must fail the session")
}

func TestImportFromSession_nonEmptyTarget(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{"public.users": 4})

	eng := &fakeEngine{nonEmpty: true}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))
	require.Empty(t, eng.restores)
	// The session must not be left stuck in "importing".
	require.Equal(t, StatusFailed, sess.Status)
	require.NotEmpty(t, sess.Error)
}

func TestImportFromSession_rowMismatch(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{"public.users": 4})

	eng := &fakeEngine{
		rowCounts: map[string]map[string]int64{
			"tgt:appdb": {"public.users": 1},
		},
	}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
	require.NotEqual(t, StatusCompleted, sess.Status)
	// A row-count mismatch after the import started must fail the session, not
	// leave it stuck in "importing".
	require.Equal(t, StatusFailed, sess.Status)
	require.NotEmpty(t, sess.Error)
	reloaded, gerr := svc.GetSession(context.Background(), sess.Code)
	require.NoError(t, gerr)
	require.Equal(t, StatusFailed, reloaded.Status)
	// A failed session is terminal, so its dump is useless: delete it now (P2-8).
	require.NotContains(t, fs.objects, DumpKey(sess.Code), "a terminally failed import must delete the dump from S3")
}

func TestImportFromSession_dumpTooLargeRefusedBeforeDownload(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{"public.users": 4})
	// The recorded dump size exceeds the in-memory ceiling (e.g. a tampered or
	// foreign upload — the exporter enforces the same limit). The target must
	// refuse before pulling the object into RAM.
	sess.DumpSize = 2 * MaxSessionDumpBytes

	eng := &fakeEngine{}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)

	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Contains(t, err.Error(), "direct-pull")
	require.Empty(t, eng.restores, "an oversized dump must never be downloaded or restored")
	require.NotContains(t, rec.phases(), PhaseDownloading, "must not reach the downloading phase")
	// The cross-panel session is moved to failed, not left stuck in "importing".
	require.Equal(t, StatusFailed, sess.Status)
	require.NotEmpty(t, sess.Error)
}

func TestImportFromSession_notExported(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err) // still waiting, not exported

	eng := &fakeEngine{}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err = o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
}

// ---------------------------------------------------------------------------
// cleanup + misc
// ---------------------------------------------------------------------------

func TestDirect_cleansWorkDir(t *testing.T) {
	dir := t.TempDir()
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}}
	rec := &fakeRecorder{}
	o := NewOrchestrator(eng, nil, nil, dir, core.Discard())
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
	require.NoDirExists(t, dir, "workDir must be removed on return")
}

func TestRecorderStageError_doesNotMaskOutcome(t *testing.T) {
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}}
	rec := &fakeRecorder{stageErr: core.InternalError("store write failed")}
	o := newOrch(t, eng, nil, nil)
	// A Stage error is logged, not fatal: the migration still succeeds.
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
	require.True(t, rec.succeeded)
}

var _ PgEngine = (*fakeEngine)(nil)
var _ Recorder = (*fakeRecorder)(nil)
