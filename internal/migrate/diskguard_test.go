package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// fillingEngine is a fakeEngine whose restore of one database fills the disk and is
// then killed with its context, like pg_restore.
type fillingEngine struct {
	*fakeEngine
	database string
	disk     *fakeDisk
}

func (e *fillingEngine) Restore(ctx context.Context, conn ConnInfo, dumpPath, database string, opts RestoreOpts) error {
	if ctx.Err() != nil {
		return ctx.Err() // no command is started then
	}
	if err := e.fakeEngine.Restore(ctx, conn, dumpPath, database, opts); err != nil {
		return err
	}
	name := database
	if opts.Create {
		name = opts.Source.Database
	}
	if name != e.database {
		return nil
	}
	e.disk.free.Store(uint64(minDiskHeadroom) - 1)
	select {
	case <-ctx.Done():
		return core.ExecError("pg_restore into %s failed", database).Wrap(errors.New("signal: killed"))
	case <-time.After(20 * time.Second):
		return errors.New("nobody stopped the restore")
	}
}

// fakeDisk answers how much is free on one path and has plenty everywhere else.
type fakeDisk struct {
	path  string
	free  atomic.Uint64
	looks atomic.Int64
}

func newFakeDisk(path string) *fakeDisk {
	d := &fakeDisk{path: path}
	d.free.Store(1 << 40)
	return d
}

func (d *fakeDisk) Free(path string) (uint64, error) {
	d.looks.Add(1)
	if path == d.path {
		return d.free.Load(), nil
	}
	return 1 << 40, nil
}

// fillingOrch is an orchestrator whose restore of appdb fills the disk at path.
func fillingOrch(t *testing.T, eng *fakeEngine, path string, svc *Service, store ObjectStore) (*Orchestrator, *fakeDisk) {
	t.Helper()
	eng.dataDir = "/pgdata"
	disk := newFakeDisk(path)
	o := newOrch(t, &fillingEngine{fakeEngine: eng, database: "appdb", disk: disk}, svc, store)
	o.SetPanelRoleHardener(eng.hardener(nil))
	o.SetDiskFree(disk.Free)
	return o, disk
}

func requireStoppedForDisk(t *testing.T, err error, rec *fakeRecorder, path string) {
	t.Helper()
	require.ErrorIs(t, err, errDiskLow)
	require.Contains(t, err.Error(), "the import was stopped because the ")
	require.Contains(t, err.Error(), "("+path+") is almost full: 511 MiB is free, and the last 512 MiB are kept")
	require.NotContains(t, err.Error(), "killed")
	pe, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, pe.Hint, "free up disk space")
	require.Equal(t, err, rec.failed)
	require.Equal(t, 1, rec.failCount)
	require.False(t, rec.succeeded)
}

func TestImportFromDrop_stopsBeforeTheDiskIsFull(t *testing.T) {
	for _, path := range []string{"/pgdata", "/pgdata/pg_wal"} {
		t.Run(path, func(t *testing.T) {
			tr := newFakeDrop()
			stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{"public.t": 1})
			eng, rec := &fakeEngine{}, &fakeRecorder{}
			o, disk := fillingOrch(t, eng, path, nil, nil)
			err := o.ImportFromDrop(context.Background(), tr, dropSpec("ABCDEF"), rec)
			requireStoppedForDisk(t, err, rec, path)
			require.Contains(t, err.Error(), `the database "appdb" this import created was removed`)
			require.Contains(t, err.Error(), "the dump is kept in S3 for retry")
			require.Equal(t, []string{"appdb"}, eng.dropped)
			require.Empty(t, tr.deletes, "the dump is still needed")
			require.NoDirExists(t, o.workDir, "the downloaded dump takes space too")

			looks := disk.looks.Load()
			time.Sleep(3 * diskLookEvery)
			require.Equal(t, looks, disk.looks.Load(), "nobody looks at the disk any more")
		})
	}
}

func TestDirect_single_putsTheOriginalBackWhenTheDiskFills(t *testing.T) {
	eng, rec := &fakeEngine{existing: map[string]bool{"appdb": true}}, &fakeRecorder{}
	o, _ := fillingOrch(t, eng, "/pgdata", nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}, rec)
	requireStoppedForDisk(t, err, rec, "/pgdata")
	require.Contains(t, err.Error(), `the original "appdb" was put back unchanged`)
	require.Equal(t, []string{"appdb"}, eng.dropped)
	require.Len(t, eng.renames, 2)
	require.Equal(t, "appdb", eng.renames[1][1])
}

func TestDirect_cluster_keepsWhatIsDoneWhenTheDiskFills(t *testing.T) {
	eng, rec := &fakeEngine{databases: []DatabaseSize{{Name: "first"}, {Name: "appdb"}, {Name: "last"}}}, &fakeRecorder{}
	o, _ := fillingOrch(t, eng, "/pgdata", nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
	requireStoppedForDisk(t, err, rec, "/pgdata")
	require.Contains(t, err.Error(), `databases already migrated and verified: "first"`)
	require.Equal(t, []string{"appdb"}, eng.dropped)
	require.Len(t, eng.restores, 2, "the last one is not started")
}

// Whatever the disk guard stops, the clean-up also settles what the import put on record:
// an entry that stays would be offered for deletion, or dropped by the panel.
func TestDiskGuardSettlesTheRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		existing, held, overwrite, trusted, cluster bool
	}{
		"new database":           {},
		"empty database":         {existing: true},
		"filled in place":        {existing: true, held: true},
		"replace":                {existing: true, held: true, overwrite: true},
		"trusted, replace":       {existing: true, held: true, overwrite: true, trusted: true},
		"whole server":           {cluster: true},
		"whole server, replaced": {existing: true, overwrite: true, cluster: true},
	} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{existing: map[string]bool{"appdb": tc.existing}, databases: []DatabaseSize{{Name: "first"}, {Name: "appdb"}}}
			if tc.held {
				eng.lost = []string{"function f()"}
			}
			rec := &memLedger{}
			o, _ := fillingOrch(t, eng, "/pgdata", nil, nil)
			o.SetTrustedSource(tc.trusted)
			job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: tc.overwrite}
			if tc.cluster {
				job.Mode, job.Source, job.TargetDatabase = ModeCluster, srcConn(""), ""
			}
			err := o.Direct(t.Context(), job, rec)
			requireStoppedForDisk(t, err, &rec.fakeRecorder, "/pgdata")
			require.Empty(t, rec.swaps)
			require.Equal(t, tc.existing, eng.isExisting("appdb"))
			require.False(t, eng.isExisting(ReplacedName("appdb")))
			if !tc.cluster {
				require.Empty(t, rec.made)
				return
			}
			require.Len(t, rec.made, 1, "a repeat has to know the database that is done")
			require.True(t, rec.made[0].Name == "first" && rec.made[0].Done, "%+v", rec.made[0])
		})
	}
}

// strictStore fails like S3 does when the context of a call has ended.
type strictStore struct{ *fakeObjectStore }

func (s strictStore) PutObject(ctx context.Context, key string, data []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.fakeObjectStore.PutObject(ctx, key, data)
}

func (s strictStore) DeleteObject(ctx context.Context, key string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.fakeObjectStore.DeleteObject(ctx, key)
}

func TestImportFromSession_tellsTheOtherPanelWhenTheDiskFills(t *testing.T) {
	fs := newFakeStore()
	store := strictStore{fs}
	svc := NewService(store, exec.NewFakeRunner(), core.Discard())
	sess := exportedSession(t, svc, fs, map[string]int64{"public.t": 1})
	eng, rec := &fakeEngine{}, &fakeRecorder{}
	o, _ := fillingOrch(t, eng, "/pgdata", svc, store)
	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	requireStoppedForDisk(t, err, rec, "/pgdata")
	require.Equal(t, []string{"appdb"}, eng.dropped)

	var seen MigrationSession
	require.NoError(t, json.Unmarshal(fs.objects[SessionKey(sess.Code)], &seen))
	require.Equal(t, StatusFailed, seen.Status)
	require.Contains(t, seen.Error, "is almost full")
	require.NotContains(t, fs.objects, DumpKey(sess.Code))
}

func TestImport_temporaryFilesCanFillTheirDiskToo(t *testing.T) {
	eng, rec := &fakeEngine{}, &fakeRecorder{}
	o, disk := fillingOrch(t, eng, "", nil, nil)
	disk.path = o.workDir
	dir := o.workDir
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	requireStoppedForDisk(t, err, rec, dir)
}

// The size of the source can be unknown. An import doesn't begin on a full disk then either.
func TestImport_doesNotBeginOnAFullDisk(t *testing.T) {
	eng, rec := &fakeEngine{}, &fakeRecorder{}
	o, disk := fillingOrch(t, eng, "/pgdata", nil, nil)
	disk.free.Store(uint64(minDiskHeadroom) - 1)
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	requireStoppedForDisk(t, err, rec, "/pgdata")
	require.Empty(t, eng.restores)
	require.Equal(t, eng.created, eng.dropped)
}

// The disk fills when everything is restored and counted, before the original goes.
func TestDirect_single_theLastLookDecides(t *testing.T) {
	eng, rec := &fakeEngine{existing: map[string]bool{"appdb": true}, dataDir: "/pgdata"}, &fakeRecorder{}
	disk := newFakeDisk("/pgdata")
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(disk.Free)
	eng.restoreHook = func(string, RestoreOpts) error {
		disk.free.Store(uint64(minDiskHeadroom) - 1)
		time.Sleep(3 * diskLookEvery) // this restore doesn't notice
		return nil
	}
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}, rec)
	requireStoppedForDisk(t, err, rec, "/pgdata")
	require.Contains(t, err.Error(), "was put back unchanged")
}

// Once the logins are let in, apps may write to the copy: a disk that fills from then on
// takes nothing back, and neither does a record that cannot be written.
func TestAnOpenCopyIsNeverTakenBack(t *testing.T) {
	for _, path := range []string{"direct", "session", "upload", "whole server", "whole server, no record"} {
		t.Run(path, func(t *testing.T) {
			fs, drop := newFakeStore(), newFakeDrop()
			svc := NewService(fs, exec.NewFakeRunner(), core.Discard())
			eng, rec := &fakeEngine{dataDir: "/pgdata", databases: []DatabaseSize{{Name: "appdb"}}}, &memLedger{}
			if path == "session" || path == "upload" {
				eng.rowCounts = map[string]map[string]int64{"tgt:appdb": {"public.t": 1}}
			}
			disk, ledger := newFakeDisk("/pgdata"), &deafLedger{memLedger: rec}
			o := newOrch(t, eng, svc, fs)
			o.SetDiskFree(disk.Free)
			eng.onCall = func(call, _ string) {
				if call == "open" {
					ledger.deaf = strings.HasSuffix(path, "no record")
					if !ledger.deaf {
						disk.free.Store(uint64(minDiskHeadroom) - 1)
						time.Sleep(3 * diskLookEvery)
					}
				}
			}
			var err error
			switch path {
			case "direct":
				err = o.Direct(t.Context(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, ledger)
			case "session":
				err = o.ImportFromSession(t.Context(), exportedSession(t, svc, fs, map[string]int64{"public.t": 1}), tgtConn(), ledger)
			case "upload":
				stageDrop(t, drop, "ABCDEF", []byte("PGDMP"), map[string]int64{"public.t": 1})
				err = o.ImportFromDrop(t.Context(), drop, dropSpec("ABCDEF"), ledger)
			default:
				err = o.Direct(t.Context(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, ledger)
			}
			require.NoError(t, err)
			require.Empty(t, eng.dropped)
			require.True(t, eng.isExisting("appdb"))
			require.True(t, rec.succeeded)
		})
	}
}

// deafLedger stops taking entries.
type deafLedger struct {
	*memLedger
	deaf bool
}

func (l *deafLedger) RecordMade(ctx context.Context, m MadeObject) error {
	if l.deaf || ctx.Err() != nil {
		return errors.New("database is locked")
	}
	return l.memLedger.RecordMade(ctx, m)
}

func TestGuardDisk_leavesOtherEndsAlone(t *testing.T) {
	// A disk that cannot be measured does not stop an import.
	eng, rec := &fakeEngine{dataDir: "/pgdata"}, &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(func(string) (uint64, error) { return 0, os.ErrPermission })
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}
	require.NoError(t, o.Direct(context.Background(), job, rec))
	require.True(t, rec.succeeded)

	// The deadline of the import keeps its own message.
	ctx, cancel := context.WithCancel(context.Background())
	o = newOrch(t, &fakeEngine{}, nil, nil)
	guarded, unguard := o.guardDisk(ctx, tgtConn())
	cancel()
	<-guarded.Done()
	killed := errors.New("signal: killed")
	require.Equal(t, killed, diskCause(guarded, killed))
	_, err := unguard()
	require.NoError(t, err)

	// A PostgreSQL somewhere else has its own disk; here only the dump needs space.
	var paths []string
	eng = &fakeEngine{dataDir: "/pgdata"}
	o = newOrch(t, eng, nil, nil)
	o.SetDiskFree(func(p string) (uint64, error) { paths = append(paths, p); return 1 << 40, nil })
	_, unguard = o.guardDisk(context.Background(), srcConn("appdb"))
	_, _ = unguard()
	require.NotEmpty(t, paths)
	require.NotContains(t, strings.Join(paths, " "), "/pgdata")
}

// ---- what the source says about its size ------------------------------------

func stageDropSize(t *testing.T, size int64) *fakeDropTransport {
	t.Helper()
	tr := newFakeDrop()
	stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{})
	var meta map[string]any
	require.NoError(t, json.Unmarshal(tr.objects[DropMetaKey("ABCDEF")], &meta))
	require.NotContains(t, meta, "database_size", "as a push script before v0.21.0 writes it")
	meta["database_size"] = size
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	tr.put(DropMetaKey("ABCDEF"), raw)
	return tr
}

func TestImportFromDrop_checksTheSizeTheSourceReports(t *testing.T) {
	// The dump has 5 bytes, the database behind it 2 GiB.
	run := func(size int64, free uint64) (error, *fakeRecorder) {
		rec := &fakeRecorder{}
		o := newOrch(t, &fakeEngine{dataDir: "/pgdata"}, nil, nil)
		o.SetDiskFree(dataDiskFree(free))
		return o.ImportFromDrop(context.Background(), stageDropSize(t, size), dropSpec("ABCDEF"), rec), rec
	}
	err, rec := run(2<<30, 2<<30)
	require.Error(t, err)
	require.Contains(t, err.Error(), "the restored copy needs about 2048 MiB")
	require.NotContains(t, rec.phases(), PhaseDownloading)

	err, _ = run(2<<30, 3<<30)
	require.NoError(t, err)

	// It is a claim. One that is too small must not lower the estimate below the dump.
	err, _ = run(1, uint64(minDiskHeadroom))
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough free space")
	for _, size := range []int64{-1, maxDatabaseSize + 1, 1<<63 - 1} {
		err, rec = run(size, 1<<40)
		require.Error(t, err)
		require.Contains(t, err.Error(), "implausible database size")
		require.NotContains(t, rec.phases(), PhaseDownloading)
	}
}
