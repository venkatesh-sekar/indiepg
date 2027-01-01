package migrate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// memLedger is a Recorder that keeps the list of what imports made.
type memLedger struct {
	journalRecorder
	made    []MadeObject
	pending []SwapRecord
}

func (l *memLedger) RecordMade(_ context.Context, m MadeObject) error {
	for i := range l.made {
		if l.made[i].same(m) {
			l.made[i] = m
			return nil
		}
	}
	l.made = append(l.made, m)
	return nil
}

func (l *memLedger) ListMade(context.Context) ([]MadeObject, error) {
	return append([]MadeObject(nil), l.made...), nil
}

func (l *memLedger) ForgetMade(_ context.Context, m MadeObject) error {
	for i := range l.made {
		if l.made[i].same(m) {
			l.made = append(l.made[:i:i], l.made[i+1:]...)
			return nil
		}
	}
	return nil
}

func (l *memLedger) PendingSwaps(context.Context) ([]SwapRecord, error) { return l.pending, nil }

const (
	tokenA = "00000000000000aa"
	here   = "tgt/1" // what fakeEngine.ClusterID says about the target
)

func ledgerOrch(t *testing.T, eng *fakeEngine, l *memLedger) *Orchestrator {
	t.Helper()
	o := newOrch(t, eng, nil, nil)
	o.ledger, o.source = l, "system 1"
	return o
}

func TestLeftovers(t *testing.T) {
	copyOf := func(oid uint32) MadeObject {
		return MadeObject{MigrationID: 1, Token: tokenA, Kind: MadeDatabase, Name: "shop", OID: oid, Cluster: here, At: time.Now()}
	}
	with := func(m MadeObject, change func(*MadeObject)) MadeObject { change(&m); return m }
	aside := ReplacedName("shop")
	for name, tc := range map[string]struct {
		m    MadeObject
		dbs  map[string]uint32
		shut bool
		// left is the name it is listed with, "" when it is not listed.
		left       string
		open, gone bool
	}{
		"a closed copy":                     {m: copyOf(7), dbs: map[string]uint32{"shop": 7}, shut: true, left: "shop"},
		"a copy that logins can use":        {m: copyOf(7), dbs: map[string]uint32{"shop": 7}, left: "shop", open: true},
		"without its name yet":              {m: copyOf(7), dbs: map[string]uint32{importDBPrefix + tokenA: 7}, left: importDBPrefix + tokenA},
		"created, but not on record yet":    {m: copyOf(0), dbs: map[string]uint32{importDBPrefix + tokenA: 7}, left: importDBPrefix + tokenA},
		"announced a moment ago":            {m: copyOf(0)},
		"announced long ago, never created": {m: with(copyOf(0), func(m *MadeObject) { m.At = time.Now().Add(-2 * lateCreate) }), gone: true},
		"somebody else has the name now":    {m: copyOf(7), dbs: map[string]uint32{"shop": 8}, gone: true},
		"the same ID on another server":     {m: with(copyOf(7), func(m *MadeObject) { m.Cluster = "tgt/2" }), dbs: map[string]uint32{"shop": 7}, gone: true},
		"finished":                          {m: with(copyOf(7), func(m *MadeObject) { m.Done = true }), dbs: map[string]uint32{"shop": 7}},
		"its import is still running":       {m: with(copyOf(7), func(m *MadeObject) { m.MigrationID = 2 }), dbs: map[string]uint32{"shop": 7}},
		"an original set aside":             {m: with(copyOf(7), func(m *MadeObject) { m.Kind = MadeOriginal }), dbs: map[string]uint32{aside: 7}, left: aside},
		"an original somebody took back":    {m: with(copyOf(7), func(m *MadeObject) { m.Kind = MadeOriginal }), dbs: map[string]uint32{"shop": 7}, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{existing: map[string]bool{}, oids: tc.dbs, shut: map[string]bool{}}
			for db := range tc.dbs {
				eng.existing[db], eng.shut[db] = true, tc.shut
			}
			left, gone, err := Leftovers(context.Background(), eng, tgtConn(), []MadeObject{tc.m}, func(id int64) bool { return id == 2 })
			require.NoError(t, err)
			require.Equal(t, tc.gone, len(gone) == 1)
			if tc.left == "" {
				require.Empty(t, left)
				return
			}
			require.Len(t, left, 1)
			require.Equal(t, tc.left, left[0].Current)
			require.Equal(t, uint32(7), left[0].OID)
			require.Equal(t, tc.open, left[0].Open)
		})
	}
}

// Only the exact role a stopped import from the same source added is ever its own.
func TestOwnRoles(t *testing.T) {
	entry := MadeObject{Token: tokenA, Kind: MadeRole, Name: "app", OID: 7, Cluster: here, Source: "system 1"}
	for name, tc := range map[string]struct {
		change func(*MadeObject)
		role   roleUse
		own    bool
	}{
		"the same role":                       {role: roleUse{OID: 7}, own: true},
		"made anew under the name":            {role: roleUse{OID: 8}},
		"made anew with a copy of the mark":   {role: roleUse{OID: 8, Comment: roleComment(tokenA)}},
		"stopped before the ID was on record": {change: func(m *MadeObject) { m.OID = 0 }, role: roleUse{OID: 7, Comment: roleComment(tokenA)}, own: true},
		"no ID and no mark":                   {change: func(m *MadeObject) { m.OID = 0 }, role: roleUse{OID: 7}},
		"from another source":                 {change: func(m *MadeObject) { m.Source = "system 2" }, role: roleUse{OID: 7}},
		"on another server":                   {change: func(m *MadeObject) { m.Cluster = "tgt/2" }, role: roleUse{OID: 7}},
	} {
		t.Run(name, func(t *testing.T) {
			m := entry
			if tc.change != nil {
				tc.change(&m)
			}
			o := ledgerOrch(t, &fakeEngine{}, &memLedger{made: []MadeObject{m}})
			own, _, err := o.ownRoles(context.Background(), tgtConn(), ServerRoles{Roles: map[string]roleUse{"app": tc.role}}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.own, own["app"] == tokenA)
		})
	}
}

func TestOwnRoles_databasesOfTheSameImportMayUseThem(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{"shop": true}, oids: map[string]uint32{"shop": 7}}
	o := ledgerOrch(t, eng, &memLedger{made: []MadeObject{{Token: tokenA, Kind: MadeDatabase, Name: "shop", OID: 7, Cluster: here, Source: "system 1", Done: true}}})
	_, dbs, err := o.ownRoles(context.Background(), tgtConn(), ServerRoles{}, []string{"blog"})
	require.NoError(t, err)
	require.Equal(t, []string{"blog", "shop"}, dbs)
}

// PostgreSQL may finish a CREATE DATABASE after the import was stopped, before its ID was
// on record. Until the panel has dropped that database, a role that owns it is still the import's.
func TestOwnRoles_databaseWithoutItsID(t *testing.T) {
	late := MadeObject{Token: tokenA, Kind: MadeDatabase, Name: "shop", Cluster: here, Source: "system 1"}
	other := MadeObject{Token: "00000000000000bb", Kind: MadeDatabase, Name: "wiki", Cluster: here, Source: "system 2"}
	o := ledgerOrch(t, &fakeEngine{}, &memLedger{made: []MadeObject{late, other}})
	_, dbs, err := o.ownRoles(context.Background(), tgtConn(), ServerRoles{}, []string{"blog"})
	require.NoError(t, err)
	require.Equal(t, []string{"blog", importDBPrefix + tokenA}, dbs)
}

// A repeat removes the closed copy that a stopped import left, and nothing else.
func TestSettleEarlier(t *testing.T) {
	copy := MadeObject{MigrationID: 1, Token: tokenA, Kind: MadeDatabase, Name: "shop", OID: 7, Cluster: here}
	for name, tc := range map[string]struct {
		oid     uint32
		open    bool
		done    bool
		pending []SwapRecord
		dropped bool
		refused bool
	}{
		"the closed copy":              {oid: 7, dropped: true},
		"the copy, opened since":       {oid: 7, open: true},
		"another database of the name": {oid: 8},
		"finished":                     {oid: 7, open: true, done: true},
		"its original still waits":     {oid: 7, pending: []SwapRecord{{Name: "shop", Backup: ReplacedName("shop")}}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{existing: map[string]bool{"shop": true}, oids: map[string]uint32{"shop": tc.oid}, shut: map[string]bool{"shop": !tc.open}}
			m := copy
			m.Done = tc.done
			l := &memLedger{made: []MadeObject{m}, pending: tc.pending}
			err := ledgerOrch(t, eng, l).settleEarlier(context.Background(), tgtConn(), "shop")
			require.Equal(t, tc.refused, err != nil)
			require.Equal(t, tc.dropped, !eng.isExisting("shop"))
			require.Equal(t, tc.dropped, len(l.made) == 0)
		})
	}
}

// A database is on record, under a name nobody can know, before it exists.
func TestImportRecordsItsDatabaseFirst(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{}, dumpInfo: DumpInfo{SizeBytes: 1}}
	l := &memLedger{}
	seen := 0
	eng.onCall = func(op, name string) {
		if op != "create" {
			return
		}
		seen++
		m := importDBRE.FindStringSubmatch(name)
		require.NotNil(t, m, "created as %s", name)
		require.True(t, len(l.made) > 0 && l.made[len(l.made)-1].Token == m[1], "%s is not on record", name)
	}
	require.NoError(t, newOrch(t, eng, nil, nil).Direct(context.Background(),
		Job{Mode: ModeSingleDB, Source: srcConn("shop"), Target: tgtConn(), TargetDatabase: "shop"}, l))
	require.NotZero(t, seen)
	require.True(t, eng.isExisting("shop"))
	require.Empty(t, l.made, "nothing is left to settle after a finished import")
}

// recovery of a Replace when the copy is no longer only this import's business.
func TestRecoverSwap_leavesWhatIsInUse(t *testing.T) {
	aside := ReplacedName("shop")
	swap := SwapRecord{Name: "shop", Backup: aside, OriginalOID: 5, CreatedOID: 7, Listed: true}
	run := func(shut bool, change func(*SwapRecord), dbs map[string]uint32) (*fakeEngine, SwapOutcome) {
		rec := swap
		if change != nil {
			change(&rec)
		}
		eng := &fakeEngine{existing: map[string]bool{}, oids: dbs, shut: map[string]bool{"shop": shut}}
		for db := range dbs {
			eng.existing[db] = true
		}
		return eng, RecoverSwap(context.Background(), eng, tgtConn(), rec)
	}

	t.Run("closed copy", func(t *testing.T) {
		eng, out := run(true, nil, map[string]uint32{"shop": 7, aside: 5})
		require.True(t, out.Done && out.Restored && !out.Kept)
		require.Equal(t, uint32(5), eng.oidOf("shop"))
	})
	t.Run("copy its logins can use", func(t *testing.T) {
		eng, out := run(false, nil, map[string]uint32{"shop": 7, aside: 5})
		require.True(t, out.Done && out.Opened && out.Kept && !out.Restored)
		require.Equal(t, uint32(7), eng.oidOf("shop"))
		require.Equal(t, uint32(5), eng.oidOf(aside))
		require.Empty(t, eng.dropped)
		require.Contains(t, out.Note, aside)
	})
	t.Run("a later import has the name", func(t *testing.T) {
		eng, out := run(true, func(r *SwapRecord) { r.Taken = true }, map[string]uint32{"shop": 7, aside: 5})
		require.True(t, out.Done && out.Kept && !out.Restored)
		require.Empty(t, eng.dropped)
		require.Empty(t, eng.renames)
		require.Contains(t, out.Note, "a later import")
	})
	t.Run("the drop of the original had begun", func(t *testing.T) {
		eng, out := run(false, nil, map[string]uint32{"shop": 7, importDBPrefix + tokenA: 5})
		require.True(t, out.Done)
		require.Equal(t, []string{importDBPrefix + tokenA}, eng.dropped, "the verified copy stays and the drop is finished")
		require.Equal(t, uint32(7), eng.oidOf("shop"))
	})
	t.Run("the original has a random name and there is no copy", func(t *testing.T) {
		eng, out := run(false, nil, map[string]uint32{importDBPrefix + tokenA: 5})
		require.True(t, out.Done && out.Restored)
		require.Empty(t, eng.dropped)
		require.Equal(t, uint32(5), eng.oidOf("shop"))
	})
}

// lostAnswer opens a database and reports an error all the same, as psql does when the
// connection breaks before the answer to its COMMIT is there.
type lostAnswer struct {
	*fakeEngine
	silent bool // and PostgreSQL doesn't answer any more
}

func (l lostAnswer) OpenDatabase(ctx context.Context, conn ConnInfo, name string, access []string) error {
	_ = l.fakeEngine.OpenDatabase(ctx, conn, name, access)
	return core.ExecError("server closed the connection unexpectedly")
}

func (l lostAnswer) OpenReplacement(ctx context.Context, conn ConnInfo, original, name string, held []string, trusted bool) error {
	_ = l.fakeEngine.OpenReplacement(ctx, conn, original, name, held, trusted)
	return core.ExecError("server closed the connection unexpectedly")
}

func (l lostAnswer) DatabaseByOID(ctx context.Context, conn ConnInfo, oid uint32) (string, DBIdentity, error) {
	if l.silent {
		return "", DBIdentity{}, core.ExecError("could not connect")
	}
	return l.fakeEngine.DatabaseByOID(ctx, conn, oid)
}

func TestAnOpenedImportIsNotUndone(t *testing.T) {
	for _, replace := range []bool{false, true} {
		eng := &fakeEngine{existing: map[string]bool{"shop": replace}, dumpInfo: DumpInfo{SizeBytes: 1}}
		job := Job{Mode: ModeSingleDB, Source: srcConn("shop"), Target: tgtConn(), TargetDatabase: "shop", Overwrite: replace}
		require.NoError(t, newOrch(t, lostAnswer{fakeEngine: eng}, nil, nil).Direct(context.Background(), job, &memLedger{}), "replace=%v", replace)
		require.True(t, eng.isExisting("shop"))
	}
	// Without any answer nothing is undone either: the panel settles it later.
	eng := lostAnswer{&fakeEngine{existing: map[string]bool{"shop": true}}, true}
	err := ledgerOrch(t, eng.fakeEngine, &memLedger{}).withEngine(eng).rollbackTarget(context.Background(), tgtConn(),
		&targetSwap{name: "shop", created: true, oid: 7, current: "shop", unsure: true}, core.ExecError("stopped"))
	require.ErrorContains(t, err, "nothing was undone")
	require.True(t, eng.isExisting("shop"))
}

func (o *Orchestrator) withEngine(e PgEngine) *Orchestrator { o.engine = e; return o }

// openedThen does something as soon as an import has let the logins in.
type openedThen struct {
	*fakeEngine
	then func()
}

func (e openedThen) OpenDatabase(ctx context.Context, conn ConnInfo, name string, access []string) error {
	err := e.fakeEngine.OpenDatabase(ctx, conn, name, access)
	e.then()
	return err
}

func (e openedThen) OpenReplacement(ctx context.Context, conn ConnInfo, original, name string, held []string, trusted bool) error {
	err := e.fakeEngine.OpenReplacement(ctx, conn, original, name, held, trusted)
	e.then()
	return err
}

// From the moment the logins are in, apps write to the copy. A disk that runs low then is
// no reason to undo the import.
func TestALowDiskUndoesNothingThatIsOpen(t *testing.T) {
	for _, way := range []string{"direct", "session", "drop"} {
		for _, existing := range []bool{false, true} {
			eng := &fakeEngine{existing: map[string]bool{"appdb": existing}, dataDir: "/pgdata", dumpInfo: DumpInfo{SizeBytes: 1},
				rowCounts: map[string]map[string]int64{"src:appdb": {"public.t": 1}, "tgt:appdb": {"public.t": 1}}}
			disk, opened := newFakeDisk("/pgdata"), 0
			low := openedThen{eng, func() {
				opened++
				disk.free.Store(uint64(minDiskHeadroom) - 1)
				time.Sleep(3 * diskLookEvery)
			}}
			fs := newFakeStore()
			svc := NewService(fs, exec.NewFakeRunner(), core.Discard())
			o := newOrch(t, low, svc, fs)
			o.SetDiskFree(disk.Free)
			var err error
			switch way {
			case "direct":
				err = o.Direct(t.Context(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: existing}, &fakeRecorder{})
			case "session":
				if existing {
					continue // it never replaces a database
				}
				sess := exportedSession(t, svc, fs, map[string]int64{"public.t": 1})
				err = o.ImportFromSession(t.Context(), sess, tgtConn(), &fakeRecorder{})
			case "drop":
				tr, spec := newFakeDrop(), dropSpec("ABCDEF")
				stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{"public.t": 1})
				spec.Overwrite = existing
				err = o.ImportFromDrop(t.Context(), tr, spec, &fakeRecorder{})
			}
			require.NoError(t, err, "%s, existing=%v", way, existing)
			require.Equal(t, 1, opened)
			require.True(t, eng.isExisting("appdb"))
			require.NotContains(t, eng.dropped, "appdb")
		}
	}
}

// failingLedger refuses to record a finished database, or to end a swap.
type failingLedger struct {
	memLedger
	done, ended error
}

func (l *failingLedger) RecordMade(ctx context.Context, m MadeObject) error {
	if m.Done && l.done != nil {
		return l.done
	}
	return l.memLedger.RecordMade(ctx, m)
}

func (l *failingLedger) SwapEnded(ctx context.Context, name string) error {
	if l.ended != nil {
		return l.ended
	}
	return l.memLedger.SwapEnded(ctx, name)
}

func TestAnUnwrittenRecordUndoesNothingThatIsOpen(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{"shop": true}, databases: []DatabaseSize{{Name: "shop"}, {Name: "blog"}}}
	job := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}
	o := newOrch(t, eng, nil, nil)
	o.SetPanelRoleHardener(eng.hardener(nil))
	require.NoError(t, o.Direct(t.Context(), job, &failingLedger{done: core.InternalError("disk I/O error")}))
	require.True(t, eng.isExisting("shop") && eng.isExisting("blog"))

	// A swap that stays on record needs the entry that says that its copy is in use.
	rec := &failingLedger{ended: core.InternalError("disk I/O error")}
	job = Job{Mode: ModeSingleDB, Source: srcConn("shop"), Target: tgtConn(), TargetDatabase: "shop", Overwrite: true}
	require.NoError(t, newOrch(t, &fakeEngine{existing: map[string]bool{"shop": true}}, nil, nil).Direct(t.Context(), job, rec))
	require.Len(t, rec.made, 1)
	require.Equal(t, rec.swaps["shop"].CreatedOID, rec.made[0].OID)
}
