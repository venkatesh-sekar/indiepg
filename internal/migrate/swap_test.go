package migrate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// journalRecorder is a fakeRecorder that also journals overwrite swaps in
// memory, the way the server's store-backed recorder does.
type journalRecorder struct {
	fakeRecorder
	jmu        sync.Mutex
	events     []string
	swaps      map[string]SwapRecord
	beginErr   error
	createdErr error
}

func (j *journalRecorder) SwapBegun(_ context.Context, name, backup string, oid uint32) error {
	j.jmu.Lock()
	defer j.jmu.Unlock()
	j.events = append(j.events, "begun:"+name)
	if j.beginErr != nil {
		return j.beginErr
	}
	if j.swaps == nil {
		j.swaps = map[string]SwapRecord{}
	}
	j.swaps[name] = SwapRecord{Name: name, Backup: backup, OriginalOID: oid}
	return nil
}

func (j *journalRecorder) SwapCreated(_ context.Context, name string, oid uint32) error {
	j.jmu.Lock()
	defer j.jmu.Unlock()
	j.events = append(j.events, "created:"+name)
	if j.createdErr != nil {
		return j.createdErr
	}
	rec := j.swaps[name]
	rec.CreatedOID = oid
	j.swaps[name] = rec
	return nil
}

func (j *journalRecorder) SwapEnded(_ context.Context, name string) error {
	j.jmu.Lock()
	defer j.jmu.Unlock()
	j.events = append(j.events, "ended:"+name)
	delete(j.swaps, name)
	return nil
}

func (j *journalRecorder) record(name string) (SwapRecord, bool) {
	j.jmu.Lock()
	defer j.jmu.Unlock()
	r, ok := j.swaps[name]
	return r, ok
}

// dbState copies the databases the fake server holds (names, OIDs, validity):
// what a crash at this instant would leave behind for recovery.
func (f *fakeEngine) dbState() *fakeEngine {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &fakeEngine{exists: f.exists, nextOID: f.nextOID,
		existing: map[string]bool{}, oids: map[string]uint32{}, invalid: map[string]bool{}, closed: map[string]bool{}}
	for k, v := range f.closed {
		c.closed[k] = v
	}
	for k, v := range f.existing {
		c.existing[k] = v
	}
	for k, v := range f.oids {
		c.oids[k] = v
	}
	for k, v := range f.invalid {
		c.invalid[k] = v
	}
	return c
}

func (f *fakeEngine) oidOf(name string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.oids[name]
}

// crash is the state a panel crash would leave: the databases and the journal.
type crash struct {
	eng *fakeEngine
	rec SwapRecord
}

// overwriteFixture is an overwrite of an existing "appdb" whose original has a
// known OID.
func overwriteFixture(t *testing.T) (*fakeEngine, *journalRecorder, *Orchestrator, Job, uint32) {
	t.Helper()
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app", dumpInfo: DumpInfo{SizeBytes: 1}}
	id, err := eng.DatabaseIdentity(context.Background(), tgtConn(), "appdb")
	require.NoError(t, err)
	rec := &journalRecorder{}
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	return eng, rec, newOrch(t, eng, nil, nil), job, id.OID
}

// crashOnCall runs the overwrite and captures the state at the first op on
// name, then lets the job carry on (its later steps do not matter: the
// captured state is what a crash at that point would have left).
func crashOnCall(t *testing.T, op, name string) (crash, uint32) {
	t.Helper()
	eng, rec, o, job, origOID := overwriteFixture(t)
	var got *crash
	eng.onCall = func(o, n string) {
		if importDBRE.MatchString(n) {
			n = "appdb" // the copy, before it has its name
		}
		if got == nil && o == op && n == name {
			r, ok := rec.record("appdb")
			require.True(t, ok, "the swap is journaled before %s %s", op, name)
			got = &crash{eng: eng.dbState(), rec: r}
		}
	}
	_ = o.Direct(context.Background(), job, rec)
	require.NotNil(t, got, "the job never reached %s %s", op, name)
	return *got, origOID
}

// ---- journaling during a live job -----------------------------------------

func TestSwapJournal_singleOverwriteBracketsTheSwap(t *testing.T) {
	eng, rec, o, job, origOID := overwriteFixture(t)
	eng.onCall = func(op, name string) {
		if op == "rename" && name == "appdb" {
			r, ok := rec.record("appdb")
			require.True(t, ok, "journaled before the original is renamed")
			require.Equal(t, SwapRecord{Name: "appdb", Backup: ReplacedName("appdb"), OriginalOID: origOID}, r)
		}
		if op == "drop" && name == ReplacedName("appdb") {
			r, _ := rec.record("appdb")
			require.Equal(t, eng.oidOf("appdb"), r.CreatedOID, "the import's own database is on record")
			require.NotEqual(t, origOID, r.CreatedOID)
		}
	}
	require.NoError(t, o.Direct(context.Background(), job, rec))
	require.Equal(t, []string{"begun:appdb", "created:appdb", "ended:appdb"}, rec.events)
	_, ok := rec.record("appdb")
	require.False(t, ok, "a committed swap is forgotten")
}

func TestSwapJournal_rollbackEndsTheSwap(t *testing.T) {
	eng, rec, o, job, _ := overwriteFixture(t)
	eng.restoreErr = core.ExecError("pg_restore error: boom")
	require.Error(t, o.Direct(context.Background(), job, rec))
	require.Equal(t, []string{"begun:appdb", "created:appdb", "ended:appdb"}, rec.events)
}

// A rollback that cannot rename the original back keeps the journal entry, so
// the next start retries the recovery.
func TestSwapJournal_failedRollbackKeepsTheEntry(t *testing.T) {
	eng, rec, o, job, origOID := overwriteFixture(t)
	eng.restoreErr = core.ExecError("pg_restore error: boom")
	eng.onCall = func(op, name string) {
		if op == "rename" && name == ReplacedName("appdb") {
			eng.renameErr = errors.New("rename refused")
		}
	}
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "still named")
	r, ok := rec.record("appdb")
	require.True(t, ok)
	require.Equal(t, origOID, r.OriginalOID)
	require.NotContains(t, rec.events, "ended:appdb")
}

// A rename that failed after it closed the original: the entry is only forgotten
// once the original accepts connections again, as it did before.
func TestSwapJournal_failedMoveLeavesTheOriginalOpen(t *testing.T) {
	for _, tc := range []struct {
		name             string
		closed, cannot   bool
		allowed          []string
		closedAfter, end bool
	}{
		{name: "opened again", allowed: []string{"appdb"}, end: true},
		{name: "cannot be opened now", cannot: true, allowed: []string{"appdb"}, closedAfter: true},
		{name: "was closed before", closed: true, closedAfter: true, end: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, rec, o, job, origOID := overwriteFixture(t)
			if tc.closed {
				eng.close("appdb")
			}
			if tc.cannot {
				eng.allowErr = errors.New("connection refused")
			}
			eng.onCall = func(op, name string) {
				if op == "rename" {
					eng.close(name)
					eng.renameErr = errors.New("connection lost")
				}
			}
			err := o.Direct(context.Background(), job, rec)
			require.Error(t, err)
			require.Equal(t, tc.allowed, eng.allowed)
			require.Equal(t, tc.closedAfter, eng.closed["appdb"])
			r, kept := rec.record("appdb")
			require.Equal(t, tc.end, !kept)
			if tc.end {
				require.Contains(t, err.Error(), "nothing was changed")
				return
			}
			require.NotContains(t, err.Error(), "nothing was changed")
			require.Contains(t, err.Error(), "ALLOW_CONNECTIONS true")
			require.Equal(t, origOID, r.OriginalOID)

			// The next start opens it.
			eng.allowErr = nil
			require.True(t, RecoverSwap(context.Background(), eng, tgtConn(), r).Done)
			require.False(t, eng.closed["appdb"])
		})
	}
}

// The rename went through but its answer was lost: the original is safe under
// the other name, and the job must not claim that nothing was changed.
func TestSwapJournal_lostAnswerOfTheMove(t *testing.T) {
	eng, rec, o, job, _ := overwriteFixture(t)
	eng.onCall = func(op, name string) {
		if op == "rename" && name == "appdb" {
			eng.onCall = nil
			require.NoError(t, eng.RenameDatabase(context.Background(), tgtConn(), name, ReplacedName(name)))
			eng.renameErr = errors.New("connection lost")
		}
	}
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "nothing was changed")
	require.Contains(t, err.Error(), ReplacedName("appdb"))
	_, kept := rec.record("appdb")
	require.True(t, kept, "the next start puts it back")
}

// An original that stayed closed when it was moved aside is open again after the
// rollback, or the entry is kept so that the next start opens it.
func TestSwapJournal_rollbackOpensTheOriginal(t *testing.T) {
	for _, cannot := range []bool{false, true} {
		eng, rec, o, job, _ := overwriteFixture(t)
		eng.restoreErr = core.ExecError("pg_restore error: boom")
		eng.onCall = func(op, name string) {
			if op == "rename" && name == "appdb" {
				eng.close(name)
			}
		}
		if cannot {
			eng.allowErr = errors.New("connection refused")
		}
		err := o.Direct(context.Background(), job, rec)
		require.Error(t, err)
		require.Equal(t, []string{"appdb"}, eng.allowed)
		require.Equal(t, cannot, eng.closed["appdb"])
		_, kept := rec.record("appdb")
		require.Equal(t, cannot, kept)
		require.Equal(t, cannot, strings.Contains(err.Error(), "ALLOW_CONNECTIONS true"), err.Error())
	}
}

func TestSwapJournal_unrecordableSwapChangesNothing(t *testing.T) {
	eng, rec, o, job, _ := overwriteFixture(t)
	rec.beginErr = errors.New("disk full")
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "nothing was changed")
	require.Empty(t, eng.renames)
	require.Empty(t, eng.created)
}

func TestSwapJournal_unrecordableCreateRollsBack(t *testing.T) {
	eng, rec, o, job, origOID := overwriteFixture(t)
	rec.createdErr = errors.New("disk full")
	err := o.Direct(context.Background(), job, rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "put back unchanged")
	require.Len(t, eng.dropped, 1)
	require.Regexp(t, importDBRE, eng.dropped[0], "the copy never had the name of the original")
	require.Equal(t, origOID, eng.oidOf("appdb"))
	require.Empty(t, eng.restores, "nothing is restored into an unrecorded copy")
	require.Equal(t, []string{"begun:appdb", "created:appdb", "ended:appdb"}, rec.events)
}

func TestSwapJournal_clusterRecordsEachCreatedDatabase(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb"}, {Name: "analytics"}},
		dumpInfo:  DumpInfo{SizeBytes: 1},
		existing:  map[string]bool{"appdb": true, "analytics": true},
	}
	rec := &journalRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, rec))
	require.Equal(t, []string{
		"begun:appdb", "created:appdb", "ended:appdb",
		"begun:analytics", "created:analytics", "ended:analytics",
	}, rec.events)
}

// ---- recovery after a crash ------------------------------------------------

func TestRecoverSwap_crashAfterRenameAsideBeforeRestore(t *testing.T) {
	c, origOID := crashOnCall(t, "create", "appdb")
	require.False(t, c.eng.isExisting("appdb"))
	require.Zero(t, c.rec.CreatedOID)

	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.True(t, out.Restored)
	require.Contains(t, out.Note, "put the original")
	require.Empty(t, c.eng.dropped, "nothing is dropped")
	require.Equal(t, origOID, c.eng.oidOf("appdb"), "the original is back under its name")
	require.False(t, c.eng.isExisting(ReplacedName("appdb")))
	require.Equal(t, []string{"appdb"}, c.eng.allowed, "the restored original accepts connections again")
}

// A crash between refusing connections to the original and renaming it leaves
// the original in place but refusing connections: recovery allows them again.
func TestRecoverSwap_crashBeforeRenameAllowsConnectionsAgain(t *testing.T) {
	c, origOID := crashOnCall(t, "rename", "appdb")
	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Contains(t, out.Note, "never moved aside")
	require.Equal(t, origOID, c.eng.oidOf("appdb"))
	require.Equal(t, []string{"appdb"}, c.eng.allowed)
	require.Empty(t, c.eng.renames)

	c, _ = crashOnCall(t, "rename", "appdb")
	c.eng.allowErr = errors.New("boom")
	out = RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.False(t, out.Done, "recovery retries on the next start")
	require.Contains(t, out.Note, "ALLOW_CONNECTIONS true")
}

func TestRecoverSwap_crashMidRestore(t *testing.T) {
	eng, rec, o, job, origOID := overwriteFixture(t)
	var c crash
	eng.restoreHook = func(string, RestoreOpts) error {
		r, _ := rec.record("appdb")
		c = crash{eng: eng.dbState(), rec: r}
		return errors.New("killed")
	}
	_ = o.Direct(context.Background(), job, rec)
	require.NotZero(t, c.rec.CreatedOID)

	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Restored)
	require.Contains(t, out.Note, "this import's copy was dropped")
	require.Equal(t, []string{"appdb"}, c.eng.dropped, "only the partial copy is dropped")
	require.Equal(t, origOID, c.eng.oidOf("appdb"))
}

// Verified but not committed: the job never succeeded, so the target goes back
// to what it was before the job (the import can be re-run; the original cannot).
func TestRecoverSwap_crashAfterVerifyBeforeDroppingOriginal(t *testing.T) {
	c, origOID := crashOnCall(t, "drop", ReplacedName("appdb"))
	require.NotZero(t, c.rec.CreatedOID)

	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Restored)
	require.Equal(t, []string{"appdb"}, c.eng.dropped)
	require.Equal(t, origOID, c.eng.oidOf("appdb"))
}

// The original was already dropped by the commit: the verified copy is all
// there is, and it is never dropped.
func TestRecoverSwap_crashAfterOriginalDropped(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}}
	id, _ := eng.DatabaseIdentity(context.Background(), tgtConn(), "appdb")
	rec := SwapRecord{Name: "appdb", Backup: ReplacedName("appdb"), OriginalOID: id.OID + 100, CreatedOID: id.OID}

	out := RecoverSwap(context.Background(), eng, tgtConn(), rec)
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Contains(t, out.Note, "passed verification")
	require.Empty(t, eng.dropped)
	require.Empty(t, eng.renames)
}

// A crash during recovery itself (the partial copy dropped, the rename not yet
// done) is finished by the next start.
func TestRecoverSwap_crashMidRecovery(t *testing.T) {
	c, origOID := crashOnCall(t, "drop", ReplacedName("appdb"))
	c.eng.renameErr = errors.New("connection lost")
	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.False(t, out.Done, "kept for the next start")
	require.Contains(t, out.Note, "could not rename the original")
	require.False(t, c.eng.isExisting("appdb"), "the partial copy is gone")

	c.eng.renameErr = nil
	out = RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Restored)
	require.Equal(t, []string{"appdb"}, c.eng.dropped, "nothing more is dropped")
	require.Equal(t, origOID, c.eng.oidOf("appdb"))

	// And a third run (say the journal entry could not be cleared) is a no-op.
	out = RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Contains(t, out.Note, "unchanged")
	require.Len(t, c.eng.renames, 2)
}

func TestRecoverSwap_dropFailureKeepsTheEntry(t *testing.T) {
	c, _ := crashOnCall(t, "drop", ReplacedName("appdb"))
	c.eng.dropErr = errors.New("database is being accessed by other users")
	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.False(t, out.Done)
	require.Contains(t, out.Note, "could not drop this import's copy")
	require.Empty(t, c.eng.renames, "the original stays safe aside")
}

// Ambiguous: something else now holds the target name (the app or the
// operator created it after the original was moved aside). Nothing is dropped
// or renamed, and the note names both databases and the manual fix.
func TestRecoverSwap_ambiguousTargetIsLeftAlone(t *testing.T) {
	c, origOID := crashOnCall(t, "create", "appdb")
	c.eng.existing["appdb"] = true // created by someone else

	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Empty(t, c.eng.dropped)
	require.Empty(t, c.eng.renames)
	require.Contains(t, out.Note, "changed nothing")
	require.Contains(t, out.Note, `"`+ReplacedName("appdb")+`"`)
	require.Contains(t, out.Note, "never recorded creating it")
	require.Contains(t, out.Note, "drop \"appdb\" and rename")
	require.Equal(t, origOID, c.eng.oidOf(ReplacedName("appdb")))
}

// A restore that reports the database it made is recovered after a crash: what
// it left is replaced by the original.
func TestRecoverSwap_clusterCrashAfterCreationRestoresTheOriginal(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}, dumpInfo: DumpInfo{SizeBytes: 1},
		existing: map[string]bool{"appdb": true}}
	rec := &journalRecorder{}
	var c crash
	eng.restoreHook = func(_ string, opts RestoreOpts) error {
		require.NoError(t, eng.createFrom(opts))
		r, _ := rec.record("appdb")
		c = crash{eng: eng.dbState(), rec: r}
		return errors.New("killed")
	}
	o := newOrch(t, eng, nil, nil)
	_ = o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, rec)

	require.NotZero(t, c.rec.CreatedOID)
	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.True(t, out.Restored)
	require.Equal(t, []string{"appdb"}, c.eng.dropped)
}

// Somebody took the name while the copy did not exist yet: nothing says that this is the
// import's, so both databases are kept.
func TestRecoverSwap_clusterNameTakenBySomebodyElse(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}, dumpInfo: DumpInfo{SizeBytes: 1},
		existing: map[string]bool{"appdb": true}}
	rec := &journalRecorder{}
	var c crash
	eng.restoreHook = func(string, RestoreOpts) error {
		eng.mu.Lock()
		eng.setExisting("appdb", true)
		eng.mu.Unlock()
		r, _ := rec.record("appdb")
		c = crash{eng: eng.dbState(), rec: r}
		return errors.New("killed")
	}
	o := newOrch(t, eng, nil, nil)
	_ = o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, rec)

	out := RecoverSwap(context.Background(), c.eng, tgtConn(), c.rec)
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Empty(t, c.eng.dropped)
	require.Empty(t, c.eng.renames)
	require.Contains(t, out.Note, "is safe as")
}

func TestRecoverSwap_refusesWhatItCannotProve(t *testing.T) {
	ctx := context.Background()
	newState := func() (*fakeEngine, SwapRecord) {
		eng := &fakeEngine{existing: map[string]bool{ReplacedName("appdb"): true}}
		id, _ := eng.DatabaseIdentity(ctx, tgtConn(), ReplacedName("appdb"))
		return eng, SwapRecord{Name: "appdb", Backup: ReplacedName("appdb"), OriginalOID: id.OID}
	}

	t.Run("moved-aside name holds a different database", func(t *testing.T) {
		eng, rec := newState()
		rec.OriginalOID++
		out := RecoverSwap(ctx, eng, tgtConn(), rec)
		require.True(t, out.Done)
		require.Contains(t, out.Note, "is not the original")
		require.Empty(t, eng.renames)
	})
	t.Run("original marked invalid by an interrupted drop", func(t *testing.T) {
		eng, rec := newState()
		eng.invalid = map[string]bool{ReplacedName("appdb"): true}
		out := RecoverSwap(ctx, eng, tgtConn(), rec)
		require.True(t, out.Done)
		require.Contains(t, out.Note, "marked invalid")
		require.Empty(t, eng.renames)
	})
	t.Run("inconsistent record", func(t *testing.T) {
		eng, rec := newState()
		rec.Backup = "someone_elses_db"
		out := RecoverSwap(ctx, eng, tgtConn(), rec)
		require.True(t, out.Done)
		require.Contains(t, out.Note, "inconsistent")
		require.Empty(t, eng.renames)
		require.Empty(t, eng.dropped)
	})
	t.Run("neither original nor copy present", func(t *testing.T) {
		eng := &fakeEngine{}
		out := RecoverSwap(ctx, eng, tgtConn(), SwapRecord{Name: "appdb", Backup: ReplacedName("appdb"), OriginalOID: 1, CreatedOID: 2})
		require.True(t, out.Done)
		require.Contains(t, out.Note, "does not exist")
	})
	t.Run("postgres unreachable", func(t *testing.T) {
		eng, rec := newState()
		eng.identityErr = errors.New("connection refused")
		out := RecoverSwap(ctx, eng, tgtConn(), rec)
		require.False(t, out.Done, "kept for the next start")
		require.Empty(t, out.Note)
		require.Empty(t, eng.renames)
	})
}
