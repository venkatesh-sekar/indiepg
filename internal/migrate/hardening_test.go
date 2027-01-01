package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// notesRecorder is a fakeRecorder that also stores notes (NotesRecorder).
type notesRecorder struct {
	fakeRecorder
	notes []string
}

func (r *notesRecorder) SucceedWithNotes(ctx context.Context, src, tgt map[string]int64, notes []string) error {
	r.notes = notes
	return r.Succeed(ctx, src, tgt)
}

func (r *notesRecorder) FailWithNotes(ctx context.Context, cause error, notes []string) error {
	r.notes = notes
	return r.Fail(ctx, cause)
}

func notesContain(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

// ---- #1 cluster ownership ---------------------------------------------------

// A cluster restore must keep the source's ownership (the app roles were already
// recreated by the globals replay); --no-owner would hand every table to postgres.
func TestDirect_cluster_restoresWithOwnership(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}, dumpInfo: DumpInfo{SizeBytes: 1}}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{}))
	require.Len(t, eng.restoreOpts, 1)
	require.True(t, eng.restoreOpts[0].Create)
	require.False(t, eng.restoreOpts[0].NoOwner)
	require.False(t, eng.restoreOpts[0].NoACL)
	require.Empty(t, eng.reassigned, "cluster mode never reassigns; ownership comes from the archive")
}

// ---- #2 single-db ownership -------------------------------------------------

func TestDirect_single_handsObjectsToDatabaseOwner(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app", dumpInfo: DumpInfo{SizeBytes: 1}}
		rec := &notesRecorder{}
		o := newOrch(t, eng, nil, nil)
		o.SetTrustedSource(trusted)
		require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
		if trusted {
			require.Equal(t, []string{"appdb->app"}, eng.reassigned)
		} else {
			require.Empty(t, eng.reassigned, "the restore did it, and what postgres owns there is its own")
		}
		require.True(t, notesContain(rec.notes, `owned by "app", the database owner`), rec.notes)
		require.True(t, notesContain(rec.notes, `Who may use the 1 table(s) in "appdb"`), rec.notes)
		require.Equal(t, []string{"appdb"}, eng.readGrants, "the panel grant runs after the hand-over")
	}
}

func TestDirect_single_postgresOwnedDatabaseKeepsPostgres(t *testing.T) {
	eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}} // absent -> created owned by postgres
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "newdb"}, rec))
	require.Empty(t, eng.reassigned)
	require.True(t, notesContain(rec.notes, "owned by postgres"), rec.notes)
}

// A panel role owning the database is never handed the data.
func TestDirect_single_panelRoleOwnerNotReassigned(t *testing.T) {
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: panelAdminRole, dumpInfo: DumpInfo{SizeBytes: 1}}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{}))
	require.Empty(t, eng.reassigned)
}

// With superuser rights the restore leaves everything to postgres, functions included. A
// failure to hand them over fails the import and leaves the new database behind for nobody.
func TestDirect_single_failedHandOverUndoesTheImport(t *testing.T) {
	for _, owner := range []string{"app", "postgres"} {
		eng := &fakeEngine{owner: owner, dumpInfo: DumpInfo{SizeBytes: 1}, reassignErr: core.ExecError("boom")}
		o := newOrch(t, eng, nil, nil)
		o.SetTrustedSource(true)
		err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "newdb"}, &fakeRecorder{})
		require.ErrorContains(t, err, `could not hand the imported objects in "newdb" to "`+owner+`"`)
		require.Equal(t, []string{"newdb->" + owner}, eng.reassigned)
		require.Contains(t, eng.dropped, "newdb")
	}
}

func TestImportFromSession_handsObjectsToOwner(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{})
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app"}
	o := newOrch(t, eng, svc, fs)
	o.SetTrustedSource(true)
	require.NoError(t, o.ImportFromSession(context.Background(), sess, tgtConn(), &fakeRecorder{}))
	require.Equal(t, []string{"appdb->app"}, eng.reassigned)
}

func TestImportFromDrop_handsObjectsToOwner(t *testing.T) {
	tr := newFakeDrop()
	stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{})
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, owner: "app"}
	o := newOrch(t, eng, nil, nil)
	o.SetTrustedSource(true)
	require.NoError(t, o.ImportFromDrop(context.Background(), tr, dropSpec("ABCDEF"), &fakeRecorder{}))
	require.Equal(t, []string{"appdb->app"}, eng.reassigned)
}

// ---- #3 cross-panel export dumps the SOURCE database --------------------------

func TestExportToSession_dumpsSourceDatabaseNotReceiverName(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "newname", time.Hour)
	require.NoError(t, err)
	eng := &fakeEngine{
		version:   "16.4 (Debian 16.4-1)",
		dumpInfo:  DumpInfo{SizeBytes: 9},
		rowCounts: map[string]map[string]int64{"src:legacy_app": {"public.users": 4}},
	}
	o := newOrch(t, eng, svc, fs)
	require.NoError(t, o.ExportToSession(context.Background(), sess, srcConn("legacy_app"), &fakeRecorder{}))
	require.Equal(t, []string{"legacy_app"}, eng.dumps)
	require.Equal(t, []string{"legacy_app"}, eng.snapshots)
	require.Equal(t, map[string]int64{"public.users": 4}, sess.SourceRowCounts)
	require.Equal(t, "16.4 (Debian 16.4-1)", sess.SourcePGVersion)
}

// ---- #6 version check -------------------------------------------------------

func TestServerMajor(t *testing.T) {
	for in, want := range map[string]int{"16.4 (Debian 16.4-1.pgdg120+1)": 16, "17beta1": 17, "9.6.24": 9, " 15.2": 15} {
		got, ok := ServerMajor(in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	_, ok := ServerMajor("")
	require.False(t, ok)
}

func TestDirect_refusesNewerSourceMajor(t *testing.T) {
	for _, mode := range []Mode{ModeSingleDB, ModeCluster} {
		eng := &fakeEngine{versionByTag: map[string]string{"src": "17.2", "tgt": "16.6"}, databases: []DatabaseSize{{Name: "appdb"}}}
		o := newOrch(t, eng, nil, nil)
		err := o.Direct(context.Background(), Job{Mode: mode, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{})
		require.Error(t, err, mode)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
		require.Contains(t, err.Error(), "PostgreSQL 17 but this server runs PostgreSQL 16")
		require.Empty(t, eng.dumps, "refused before any dump")
		require.Zero(t, eng.globalsDump)
	}
}

func TestDirect_olderSourceMajorAllowed(t *testing.T) {
	eng := &fakeEngine{versionByTag: map[string]string{"src": "14.10", "tgt": "17.2"}}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{}))
}

func TestImportFromSession_refusesNewerDumpBeforeDownload(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{})
	sess.SourcePGVersion = "18.0"
	eng := &fakeEngine{versionByTag: map[string]string{"tgt": "17.2"}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, svc, fs)
	err := o.ImportFromSession(context.Background(), sess, tgtConn(), rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "PostgreSQL 18")
	require.NotContains(t, rec.phases(), PhaseDownloading)
	require.Equal(t, StatusFailed, sess.Status)
}

func TestImportFromDrop_refusesNewerDumpBeforeDownload(t *testing.T) {
	tr := newFakeDrop()
	stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{}) // meta pg_version 16.3
	eng := &fakeEngine{versionByTag: map[string]string{"tgt": "15.8"}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	err := o.ImportFromDrop(context.Background(), tr, dropSpec("ABCDEF"), rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "PostgreSQL 16 but this server runs PostgreSQL 15")
	require.NotContains(t, rec.phases(), PhaseDownloading)
}

// ---- #7 cluster source names --------------------------------------------------

func TestDirect_cluster_acceptsNonIdentifierSourceNames(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "my-app"}, {Name: "user"}, {Name: "order"}}}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{}))
	require.Equal(t, []string{"my-app", "user", "order"}, eng.dumps)
}

func TestDirect_cluster_badSourceNameRefusedBeforeAnything(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "ok"}, {Name: "bad\nname"}}}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, &fakeRecorder{})
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Zero(t, eng.globalsDump)
	require.Empty(t, eng.dumps)
	require.Empty(t, eng.renames)
	require.Empty(t, eng.dropped)
}

// ---- #8 cluster into an existing database ---------------------------------------

// Not even an empty one: what is in it was made for something else.
func TestDirect_cluster_existingDatabaseIsRefused(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "appdb"}, {Name: "fresh"}},
		existing:  map[string]bool{"appdb": true},
	}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{})
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Contains(t, err.Error(), `already exist on this server, nothing was changed: "appdb"`)
	require.Zero(t, eng.globalsRestore)
	require.Empty(t, eng.dumps)
}

// ---- #9 snapshot ------------------------------------------------------------------

func TestDirect_single_dumpsInsideSnapshotWithItsCounts(t *testing.T) {
	eng := &fakeEngine{
		snapshotCounts: map[string]int64{"public.t": 7},
		rowCounts:      map[string]map[string]int64{"src:appdb": {"public.t": 9}, "tgt:appdb": {"public.t": 7}},
	}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
	require.Equal(t, "00000003-0000001B-1", eng.dumpOpts[0].Snapshot)
	require.Equal(t, map[string]int64{"public.t": 7}, rec.srcCounts, "the snapshot's counts, not a later live count")
	require.False(t, notesContain(rec.notes, "could not be frozen"))
}

func TestDirect_single_snapshotUnavailableFallsBackWithNote(t *testing.T) {
	eng := &fakeEngine{
		snapshotErr: errors.New("pooler in transaction mode"),
		rowCounts:   map[string]map[string]int64{"src:appdb": {"public.t": 3}, "tgt:appdb": {"public.t": 3}},
	}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
	require.Empty(t, eng.dumpOpts[0].Snapshot)
	require.True(t, notesContain(rec.notes, "could not be frozen in a snapshot"), rec.notes)
}

func TestDirect_single_unfrozenMismatchHintsAtWrites(t *testing.T) {
	eng := &fakeEngine{
		snapshotErr: errors.New("no snapshot"),
		rowCounts:   map[string]map[string]int64{"src:appdb": {"public.t": 4}, "tgt:appdb": {"public.t": 3}},
	}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{})
	require.Error(t, err)
	pe, ok := err.(*core.Error)
	require.True(t, ok)
	require.Contains(t, pe.Hint, "stop writes to the source")
}

// ---- #13 disk space -----------------------------------------------------------------

func TestDirect_single_refusesWhenDiskTooSmall(t *testing.T) {
	eng := &fakeEngine{sizes: map[string]int64{"appdb": 2 << 30}}
	rec := &fakeRecorder{}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(func(string) (uint64, error) { return 1 << 30, nil })
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough free disk space")
	require.Empty(t, eng.dumps)
}

func TestDirect_single_diskWithHeadroomPasses(t *testing.T) {
	eng := &fakeEngine{sizes: map[string]int64{"appdb": 1 << 30}}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(func(string) (uint64, error) { return 2 << 30, nil })
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{}))
}

func TestImportFromDrop_refusesWhenDiskTooSmall(t *testing.T) {
	tr := newFakeDrop()
	stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{})
	rec := &fakeRecorder{}
	o := newOrch(t, &fakeEngine{}, nil, nil)
	o.SetDiskFree(func(string) (uint64, error) { return 1 << 20, nil }) // below the 512 MiB floor
	err := o.ImportFromDrop(context.Background(), tr, dropSpec("ABCDEF"), rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough free disk space")
	require.NotContains(t, rec.phases(), PhaseDownloading)
}

// ---- data-disk space for the restored copy ---------------------------------------------

// dataDiskFree reports dataFree for the data directory and plenty elsewhere.
func dataDiskFree(dataFree uint64) func(string) (uint64, error) {
	return func(path string) (uint64, error) {
		if path == "/pgdata" {
			return dataFree, nil
		}
		return 1 << 40, nil
	}
}

func TestDirect_single_overwriteRefusesWhenTheDataDiskCannotHoldBothCopies(t *testing.T) {
	eng := &fakeEngine{sizes: map[string]int64{"appdb": 1 << 30}, existing: map[string]bool{"appdb": true}, dataDir: "/pgdata"}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(1 << 30)) // the copy alone is 1 GiB, plus headroom
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}, &fakeRecorder{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough free space on the PostgreSQL data disk (/pgdata)")
	require.Contains(t, err.Error(), "nothing was changed")
	pe, _ := core.AsError(err)
	require.Contains(t, pe.Hint, "kept until its new copy is verified")
	require.Empty(t, eng.dumps, "refused before the dump")
	require.Empty(t, eng.renames, "refused before the original is moved aside")

	eng = &fakeEngine{sizes: map[string]int64{"appdb": 1 << 30}, existing: map[string]bool{"appdb": true}, dataDir: "/pgdata"}
	o = newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(2 << 30))
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}, &fakeRecorder{}))
}

func TestDirect_single_newRestoreChecksTheDataDiskToo(t *testing.T) {
	eng := &fakeEngine{sizes: map[string]int64{"appdb": 1 << 30}, dataDir: "/pgdata"}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(512 << 20))
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "PostgreSQL data disk")
	require.Empty(t, eng.created)
}

func TestDirect_single_dumpAndCopyShareOneDisk(t *testing.T) {
	eng := &fakeEngine{sizes: map[string]int64{"appdb": 1 << 30}, dataDir: "/pgdata"}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(func(string) (uint64, error) { return 2 << 30, nil }) // enough for either, not both
	o.SetSameFilesystem(func(string, string) bool { return true })
	err := o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, &fakeRecorder{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "the dump another 1024 MiB on the same disk")
}

func TestDirect_cluster_checksThePeakDataDiskUse(t *testing.T) {
	dbs := []DatabaseSize{{Name: "a", SizeBytes: 1 << 30}, {Name: "b", SizeBytes: 1 << 30}}
	// New databases accumulate: 2 GiB.
	eng := &fakeEngine{databases: dbs, dataDir: "/pgdata"}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(2 << 30))
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "to restore the cluster")
	require.Empty(t, eng.restoredGlobals, "refused before the globals replay")

	// Overwrite: each original is dropped after its copy is verified, so only
	// one extra copy is ever on disk.
	eng = &fakeEngine{databases: dbs, dataDir: "/pgdata", existing: map[string]bool{"a": true, "b": true},
		sizes: map[string]int64{"a": 1 << 30, "b": 1 << 30}}
	o = newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(2 << 30))
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}, &fakeRecorder{}))
}

func TestImportFromDrop_overwriteRefusesWhenTheDataDiskIsTooSmall(t *testing.T) {
	tr := newFakeDrop()
	stageDrop(t, tr, "ABCDEF", []byte("PGDMP"), map[string]int64{})
	rec := &fakeRecorder{}
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, sizes: map[string]int64{"appdb": 4 << 30}, dataDir: "/pgdata"}
	o := newOrch(t, eng, nil, nil)
	o.SetDiskFree(dataDiskFree(2 << 30))
	spec := dropSpec("ABCDEF")
	spec.Overwrite = true
	err := o.ImportFromDrop(context.Background(), tr, spec, rec)
	require.Error(t, err)
	require.Contains(t, err.Error(), "PostgreSQL data disk")
	require.NotContains(t, rec.phases(), PhaseDownloading)
	require.Empty(t, eng.renames)
}

// ---- #10 file modes -------------------------------------------------------------------

func TestPrepareGlobals_keepsFileOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "globals.sql")
	require.NoError(t, os.WriteFile(path, []byte("CREATE ROLE app;\n"), 0o644))
	o := newOrch(t, &fakeEngine{}, nil, nil)
	_, err := o.prepareRoles(context.Background(), Job{Source: srcConn(""), Target: tgtConn()}, path, nil)
	require.NoError(t, err)
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "password hashes must not stay world-readable")
}

func TestCreatePrivateFile_tightensExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	require.NoError(t, createPrivateFile(path))
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	require.Zero(t, st.Size())
}

// ---- #14 cleanup, warnings, role attributes ---------------------------------------------

func TestDirect_single_grantFailureIsANoteNotAFailure(t *testing.T) {
	eng := &fakeEngine{readGrantErr: core.ExecError("grant boom")}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}, rec))
	require.True(t, rec.succeeded)
	require.True(t, notesContain(rec.notes, "granting the panel read access failed"), rec.notes)
}

func TestDirect_cluster_grantFailureIsANoteNotAFailure(t *testing.T) {
	eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}, readGrantErr: core.ExecError("grant boom")}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec))
	require.True(t, rec.succeeded)
}

func TestImportFromSession_failureDropsCreatedTarget(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{})
	eng := &fakeEngine{restoreErr: core.ExecError("pg_restore error: boom")}
	o := newOrch(t, eng, svc, fs)
	require.Error(t, o.ImportFromSession(context.Background(), sess, tgtConn(), &fakeRecorder{}))
	require.Equal(t, []string{"appdb"}, eng.created)
	require.Equal(t, []string{"appdb"}, eng.dropped, "a database the import created is removed on failure")
}

func TestImportFromSession_failureKeepsPreExistingTarget(t *testing.T) {
	svc, fs := newSessionSvc(t)
	sess := exportedSession(t, svc, fs, map[string]int64{})
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, lost: []string{"function public.f()"}, restoreErr: core.ExecError("pg_restore error: boom")}
	o := newOrch(t, eng, svc, fs)
	require.Error(t, o.ImportFromSession(context.Background(), sess, tgtConn(), &fakeRecorder{}))
	require.Empty(t, eng.dropped)
}

func TestDirect_cluster_stripsPrivilegedAttributesAndNotes(t *testing.T) {
	eng := &fakeEngine{
		globalsSQL:  "CREATE ROLE app;\nALTER ROLE app WITH SUPERUSER INHERIT NOCREATEROLE CREATEDB LOGIN REPLICATION BYPASSRLS PASSWORD 'SCRAM-SHA-256$x';\n",
		globalsNoPw: true,
	}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.NoError(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec))
	require.Contains(t, eng.restoredGlobals, "ALTER ROLE \"app\" WITH NOSUPERUSER INHERIT NOCREATEROLE CREATEDB LOGIN NOREPLICATION NOBYPASSRLS PASSWORD 'SCRAM-SHA-256$x';")
	require.True(t, notesContain(rec.notes, `"app": SUPERUSER, REPLICATION, BYPASSRLS`), rec.notes)
	require.True(t, notesContain(rec.notes, "created without one"), rec.notes)
}

// A failed run still records the notes of what it already did to the server.
func TestDirect_cluster_failureKeepsNotes(t *testing.T) {
	eng := &fakeEngine{
		databases:  []DatabaseSize{{Name: "appdb"}},
		globalsSQL: "CREATE ROLE app;\nALTER ROLE app WITH SUPERUSER LOGIN;\n",
		restoreErr: core.ExecError("pg_restore error: boom"),
	}
	rec := &notesRecorder{}
	o := newOrch(t, eng, nil, nil)
	require.Error(t, o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec))
	require.Error(t, rec.failed)
	require.True(t, notesContain(rec.notes, `"app": SUPERUSER`), rec.notes)
}

func TestDirect_cluster_failureSaysWhatWasAlreadyMigrated(t *testing.T) {
	eng := &fakeEngine{
		databases: []DatabaseSize{{Name: "a"}, {Name: "b"}},
		rowCounts: map[string]map[string]int64{"src:b": {"public.t": 2}, "tgt:b": {"public.t": 1}},
	}
	o := newOrch(t, eng, nil, nil)
	err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{})
	require.Error(t, err)
	require.Contains(t, err.Error(), `already migrated and verified: "a"`)
	require.Equal(t, []string{"b"}, eng.dropped, "only the database whose copy failed verification is removed")
}

// ---- session expiry ------------------------------------------------------------------------

func TestSession_inProgressIsNotExpiredAtTTL(t *testing.T) {
	now := time.Now().UTC()
	s := MigrationSession{ExpiresAt: now.Add(-time.Minute), Status: StatusExporting}
	require.False(t, s.IsExpired(now), "a running export outlives the waiting TTL")
	s.Status = StatusWaiting
	require.True(t, s.IsExpired(now))
	s.Status = StatusImporting
	require.True(t, s.IsExpired(now.Add(InProgressGrace)))
}

func TestTransition_exportedExtendsExpiry(t *testing.T) {
	svc, _ := newSessionSvc(t)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Minute)
	require.NoError(t, err)
	require.NoError(t, svc.Transition(context.Background(), sess, StatusExporting))
	require.NoError(t, svc.Transition(context.Background(), sess, StatusExported))
	require.True(t, sess.ExpiresAt.After(time.Now().Add(DefaultTTL-time.Minute)),
		"the target gets a full TTL to import from the moment the dump is ready")
}

func TestSanitizeGlobals_onlyAttributeWordsAreRewritten(t *testing.T) {
	in := "CREATE ROLE replication;\n" +
		"ALTER ROLE replication WITH SUPERUSER LOGIN PASSWORD 'SUPERUSER replication';\n" +
		"CREATE ROLE \"Bypassrls\";\n" +
		"ALTER ROLE \"Bypassrls\" WITH NOSUPERUSER BYPASSRLS;\n" +
		"ALTER ROLE app SET search_path TO superuser;\n" +
		"GRANT replication TO app;\n"
	out, rm := sanitizeGlobals(in)
	require.Contains(t, out, "ALTER ROLE replication WITH NOSUPERUSER LOGIN PASSWORD 'SUPERUSER replication';",
		"the role name and the password literal are untouched")
	require.Contains(t, out, "ALTER ROLE \"Bypassrls\" WITH NOSUPERUSER NOBYPASSRLS;")
	require.Contains(t, out, "ALTER ROLE app SET search_path TO superuser;", "a SET statement is untouched")
	require.Contains(t, out, "GRANT replication TO app;")
	require.Contains(t, out, "CREATE ROLE replication;")
	require.Equal(t, []string{"replication", "Bypassrls"}, rm.roles)
	require.Equal(t, []string{"SUPERUSER"}, rm.what["replication"])
	require.Equal(t, []string{"BYPASSRLS"}, rm.what["Bypassrls"])
}
