//go:build integration

package migrate

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// sameUserRunner runs the tools that the panel starts as postgres directly. The test
// already is that user, and the image has no sudo.
type sameUserRunner struct{ exec.Runner }

func (r sameUserRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	spec.AsUser = ""
	return r.Runner.Run(ctx, spec)
}

// diskWatcher uses the server while an import runs: it writes all the time and notes
// the least free space it saw.
type diskWatcher struct {
	least  uint64
	writes int
	err    error
	stop   chan struct{}
	ended  chan struct{}
}

func watchServer(conn *pgx.Conn, dir string) *diskWatcher {
	w := &diskWatcher{least: 1 << 62, stop: make(chan struct{}), ended: make(chan struct{})}
	go func() {
		defer close(w.ended)
		for w.err == nil {
			select {
			case <-w.stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			var free uint64
			if free, w.err = statfsFree(dir); w.err != nil {
				return
			}
			w.least = min(w.least, free)
			if _, w.err = conn.Exec(context.Background(), "INSERT INTO other_app VALUES (1)"); w.err == nil {
				w.writes++
			}
		}
	}()
	return w
}

// A dump of a few megabytes unpacks to more than the disk holds. Neither its size nor
// the size of the source database gives that away: the values were compressed there
// and are not here. This runs on the server itself, whose data directory is a small
// tmpfs, as the user postgres (see scripts/test-integration.sh).
func TestImportStopsBeforeTheDiskIsFullIntegration(t *testing.T) {
	pw := os.Getenv("INDIEPG_TEST_SMALL_DISK_PASSWORD")
	if pw == "" {
		t.Skip("set INDIEPG_TEST_SMALL_DISK_PASSWORD and run this on a disposable server with a small data disk, as postgres")
	}
	ctx := context.Background()
	here := ConnInfo{Host: "127.0.0.1", Port: "5432", User: "postgres", Password: pw, SSLMode: "disable"}
	env := liveEnv{src: here, tgt: here, pw: pw}
	local := ConnInfo{Host: "/var/run/postgresql", Port: "5432"}
	// Only in the server's own network is 127.0.0.1 this server and not somebody else's.
	sock := env.connect(t, local, "postgres", pw, "postgres")
	execAll(t, sock, "CREATE TEMP TABLE network (id text)", "COPY network FROM PROGRAM 'readlink /proc/self/ns/net'")
	own, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.Equal(t, own, scalar[string](t, sock, "SELECT id FROM network"))
	require.NoError(t, sock.Close(ctx))
	admin := env.connect(t, here, "postgres", pw, "postgres")
	dir := scalar[string](t, admin, "SHOW data_directory")
	started := scalar[time.Time](t, admin, "SELECT pg_postmaster_start_time()")
	total, err := statfsFree(dir)
	require.NoError(t, err)
	require.Less(t, total, uint64(1500<<20), "this test wants a small disk")
	require.Greater(t, total, uint64(minDiskHeadroom)+300<<20, "and one that an import can start on")

	execAll(t, admin, `CREATE TABLE other_app (id int)`, `CREATE DATABASE bulky`, `CREATE DATABASE small`)
	execAll(t, env.connect(t, here, "postgres", pw, "bulky"),
		`CREATE TABLE files (id int PRIMARY KEY, body text)`,
		`INSERT INTO files SELECT g, repeat('a', 1 << 20) FROM generate_series(1, 1500) g`,
		`ALTER TABLE files ALTER body SET STORAGE EXTERNAL`)
	execAll(t, env.connect(t, here, "postgres", pw, "small"),
		`CREATE TABLE files (id int PRIMARY KEY)`, `INSERT INTO files SELECT generate_series(1, 20)`)
	bucket := newFakeDrop()
	for code, db := range map[string]string{"BULKY2": "bulky", "SMALL2": "small"} {
		out, meta, err := pushDatabase(t, here, db)
		require.NoError(t, err, "%s", out)
		for key, path := range map[string]string{DropMetaKey(code): meta, DropDumpKey(code): filepath.Join(filepath.Dir(meta), "dump")} {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			bucket.put(key, data)
		}
		said, err := parseDropMeta(bucket.objects[DropMetaKey(code)])
		require.NoError(t, err)
		require.Equal(t, scalar[int64](t, admin, "SELECT pg_database_size($1::text)", db), said.DatabaseSize)
		require.Less(t, max(said.DatabaseSize, said.ByteSize), int64(60<<20), "the import has to look harmless")
	}

	log := core.Discard()
	run := func(code, target string, overwrite, trusted bool) (error, *memLedger, string) {
		o := NewOrchestrator(NewEngine(sameUserRunner{exec.NewOSRunner(log, false)}, log), nil, nil, filepath.Join(t.TempDir(), "job"), log)
		require.NoError(t, os.Mkdir(o.workDir, 0o700))
		o.SetTrustedSource(trusted)
		rec := &memLedger{}
		err := o.ImportFromDrop(ctx, bucket, DropImportSpec{Code: code, DumpKey: DropDumpKey(code), MetaKey: DropMetaKey(code),
			TargetDatabase: target, Overwrite: overwrite, Target: local}, rec)
		return err, rec, o.workDir
	}
	names := func() []string {
		rows, err := admin.Query(ctx, `SELECT 'database ' || datname FROM pg_database UNION ALL SELECT 'role ' || rolname FROM pg_roles ORDER BY 1`)
		require.NoError(t, err)
		list, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return list
	}

	for _, c := range []struct {
		name               string
		overwrite, trusted bool
	}{{"new database", false, false}, {"replace", true, false}, {"replace from a trusted source", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			if c.overwrite {
				execAll(t, admin, `DROP DATABASE IF EXISTS imported WITH (FORCE)`, `CREATE DATABASE imported`)
				execAll(t, env.connect(t, here, "postgres", pw, "imported"), `CREATE TABLE before (id int)`, `INSERT INTO before VALUES (42)`)
			}
			was := names()
			oid := scalar[*uint32](t, admin, `SELECT max(oid::text)::oid FROM pg_database WHERE datname = 'imported'`)
			watcher := watchServer(env.connect(t, here, "postgres", pw, "postgres"), dir)
			err, rec, workDir := run("BULKY2", "imported", c.overwrite, c.trusted)
			close(watcher.stop)
			<-watcher.ended
			t.Logf("least free: %d MiB, writes of another app: %d, error: %v", watcher.least>>20, watcher.writes, err)

			require.ErrorIs(t, err, errDiskLow)
			require.Equal(t, err, rec.failed)
			require.Contains(t, err.Error(), "is almost full")
			require.NoError(t, watcher.err, "other apps go on writing")
			require.Greater(t, watcher.writes, 10)
			require.Greater(t, watcher.least, uint64(128<<20), "there was room left all the time")
			// The watcher looks every few milliseconds and can miss the lowest point.
			require.Less(t, watcher.least, uint64(minDiskHeadroom)+64<<20, "the import did fill the disk")
			require.Equal(t, started, scalar[time.Time](t, admin, "SELECT pg_postmaster_start_time()"))

			require.Equal(t, was, names(), "no database and no role is left over, and none is missing")
			require.Empty(t, rec.made, "nothing is left on record either")
			require.Empty(t, rec.swaps)
			require.Equal(t, oid, scalar[*uint32](t, admin, `SELECT max(oid::text)::oid FROM pg_database WHERE datname = 'imported'`))
			require.NoDirExists(t, workDir)
			require.Empty(t, bucket.deletes)
			if c.overwrite {
				require.Contains(t, err.Error(), "was put back unchanged")
				require.Equal(t, 42, scalar[int](t, env.connect(t, here, "postgres", pw, "imported"), "SELECT id FROM before"))
			}
			// The space is free again, apart from the WAL PostgreSQL keeps for itself.
			execAll(t, admin, "CHECKPOINT")
			wal := scalar[int64](t, admin, "SELECT sum(size)::bigint FROM pg_ls_waldir()")
			free, err := statfsFree(dir)
			require.NoError(t, err)
			require.Greater(t, int64(free)+wal, int64(total)-100<<20)
		})
	}

	// One that fits is left alone.
	err, rec, _ := run("SMALL2", "imported", true, false)
	require.NoError(t, err)
	require.True(t, rec.succeeded)
	require.Equal(t, 20, scalar[int](t, env.connect(t, here, "postgres", pw, "imported"), "SELECT count(*)::int FROM files"))
}
