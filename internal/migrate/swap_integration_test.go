//go:build integration

// Live test for overwrite crash recovery against a real target server: the
// catalog lookups (OID, validity) and RecoverSwap's drop/rename, plus the
// ambiguous case where nothing may be dropped. Run with `make test-integration`
// (migrate stage); see migrate_integration_test.go for the environment.
package migrate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// A name can be given to another database at any time, so only the ID decides what is
// renamed or dropped.
func TestAnotherDatabaseOfThatNameStaysIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	name := fmt.Sprintf("exact_%d", time.Now().UnixNano()%1_000_000)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(name)+" WITH (FORCE)")
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name))
	id, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)

	for _, other := range []uint32{0, id.OID + 1} {
		require.Error(t, eng.DropExact(ctx, env.tgt, name, other))
		require.Error(t, eng.RenameExact(ctx, env.tgt, name, name+"_moved", other))
		now, err := eng.DatabaseIdentity(ctx, env.tgt, name)
		require.NoError(t, err)
		require.Equal(t, id, now, "it is as before")
	}
	require.NoError(t, eng.DropExact(ctx, env.tgt, name, id.OID))
	gone, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)
	require.False(t, gone.Exists)
}

func TestSwapRecoveryIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	name := fmt.Sprintf("swaprec_%d", time.Now().UnixNano()%1_000_000)
	backup := ReplacedName(name)

	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		for _, db := range []string{name, backup} {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(db)+" WITH (FORCE)")
		}
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name))
	orig := env.connect(t, env.tgt, "postgres", env.pw, name)
	execAll(t, orig, `CREATE TABLE kept (v text)`, `INSERT INTO kept VALUES ('original')`)
	require.NoError(t, orig.Close(ctx))

	origID, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)
	require.True(t, origID.Exists)
	require.True(t, origID.Valid)
	missing, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.False(t, missing.Exists)

	// Crash mid-restore: original renamed aside, the import's copy created and
	// recorded, a partial table restored into it.
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, name, backup))
	require.NoError(t, eng.CreateDatabase(ctx, env.tgt, name, ""))
	copyID, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)
	require.NotEqual(t, origID.OID, copyID.OID)
	moved, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.Equal(t, origID.OID, moved.OID, "a rename keeps the OID")
	partial := env.connect(t, env.tgt, "postgres", env.pw, name)
	execAll(t, partial, `CREATE TABLE half (v int)`)
	require.NoError(t, partial.Close(ctx))

	rec := SwapRecord{Name: name, Backup: backup, OriginalOID: origID.OID, CreatedOID: copyID.OID}
	out := RecoverSwap(ctx, eng, env.tgt, rec)
	require.True(t, out.Restored, out.Note)
	back := env.connect(t, env.tgt, "postgres", env.pw, name)
	require.Equal(t, "original", scalar[string](t, back, `SELECT v FROM kept`))
	require.NoError(t, back.Close(ctx))
	gone, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.False(t, gone.Exists)

	// Ambiguous: the original is aside again and a database this job never
	// recorded holds the name. Recovery must not drop or rename anything.
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, name, backup))
	require.NoError(t, eng.CreateDatabase(ctx, env.tgt, name, ""))
	out = RecoverSwap(ctx, eng, env.tgt, SwapRecord{Name: name, Backup: backup, OriginalOID: origID.OID})
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Contains(t, out.Note, "changed nothing")
	for _, db := range []string{name, backup} {
		id, err := eng.DatabaseIdentity(ctx, env.tgt, db)
		require.NoError(t, err)
		require.True(t, id.Exists, "%s is kept", db)
	}
}

// lostAnswers runs every command, but for the first n that contain text it
// reports a lost connection instead of the result.
type lostAnswers struct {
	exec.Runner
	text string
	n    int
}

func (l *lostAnswers) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := l.Runner.Run(ctx, spec)
	if err == nil && l.n > 0 && strings.Contains(strings.Join(spec.Args, " ")+spec.Stdin, l.text) {
		l.n--
		return exec.RunResult{ExitCode: 2, Stderr: "server closed the connection unexpectedly"}, core.ExecError("exit status 2")
	}
	return res, err
}

// An overwrite that fails while it moves the original aside leaves it as it was:
// under its name, with its data, and accepting connections.
func TestFailedMoveLeavesTheOriginalUsableIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	name := fmt.Sprintf("swaplost_%d", time.Now().UnixNano()%1_000_000)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	srcAdmin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		for _, db := range []string{name, ReplacedName(name)} {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(db)+" WITH (FORCE)")
		}
		_, _ = srcAdmin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(name)+" WITH (FORCE)")
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name))
	execAll(t, srcAdmin, "CREATE DATABASE "+core.QuoteIdent(name))
	execAll(t, env.connect(t, env.tgt, "postgres", env.pw, name), `CREATE TABLE kept (v text)`)
	execAll(t, env.connect(t, env.src, "postgres", env.pw, name), `CREATE TABLE items (id int)`)

	src := env.src
	src.Database = name
	for _, lost := range []string{"ALLOW_CONNECTIONS false", "RENAME TO"} {
		t.Run(lost, func(t *testing.T) {
			o, rec := env.orch(t), &journalRecorder{}
			o.engine.(*engine).runner = &lostAnswers{Runner: o.engine.(*engine).runner, text: lost, n: 1}
			require.Error(t, o.Direct(ctx, Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: name, Overwrite: true}, rec))
			if r, kept := rec.record(name); kept { // what the next start of the panel does
				require.True(t, RecoverSwap(ctx, o.engine, env.tgt, r).Done)
			}
			require.True(t, scalar[bool](t, admin, `SELECT datallowconn FROM pg_database WHERE datname = $1`, name))
			require.Equal(t, 1, scalar[int](t, env.connect(t, env.tgt, "postgres", env.pw, name),
				`SELECT count(*)::int FROM pg_class WHERE relname = 'kept'`))
		})
	}
}

// An import into an empty database keeps to the connection limit it has.
func TestRestoreKeepsToTheConnectionLimitIntegration(t *testing.T) {
	env := newLiveEnv(t)
	name := fmt.Sprintf("swaplimit_%d", time.Now().UnixNano()%1_000_000)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	srcAdmin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(name)+" WITH (FORCE)")
		_, _ = srcAdmin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(name)+" WITH (FORCE)")
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name)+" CONNECTION LIMIT 1")
	execAll(t, srcAdmin, "CREATE DATABASE "+core.QuoteIdent(name))
	execAll(t, env.connect(t, env.src, "postgres", env.pw, name), `DO $$ BEGIN FOR i IN 1..8 LOOP
		EXECUTE format('CREATE TABLE t%s AS SELECT g AS id FROM generate_series(1, 20000) g', i);
		EXECUTE format('CREATE INDEX ON t%s (id)', i);
	END LOOP; END $$`)
	src := env.src
	src.Database = name
	rec := &notesRecorder{}
	err := env.orch(t).Direct(context.Background(), Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: name}, rec)
	require.NoError(t, err, errorStderr(err))
	require.Equal(t, 1, scalar[int](t, admin, `SELECT datconnlimit FROM pg_database WHERE datname = $1`, name))
	require.Equal(t, 8, scalar[int](t, env.connect(t, env.tgt, "postgres", env.pw, name),
		`SELECT count(*)::int FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace`))
}
