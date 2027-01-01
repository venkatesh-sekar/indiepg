package migrate

import (
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Snapshot is a source transaction whose snapshot has been exported with
// pg_export_snapshot(). While it stays open, pg_dump --snapshot=<ID> dumps
// exactly what RowCounts counts, so verification compares the restore against
// the same instant the dump captured, even when the source keeps taking writes.
type Snapshot interface {
	// ID is the exported snapshot identifier for pg_dump --snapshot.
	ID() string
	// RowCounts counts every user BASE TABLE inside the snapshot, keyed
	// "schema.table" like PgEngine.RowCounts.
	RowCounts(ctx context.Context) (map[string]int64, error)
	// Close ends the exporting transaction and the connection. Safe to call twice.
	Close()
}

// snapshotCloseTimeout bounds the rollback/close of the exporting session.
const snapshotCloseTimeout = 10 * time.Second

// pgxSnapshot is the production Snapshot: one pgx connection holding a
// REPEATABLE READ, READ ONLY transaction open for the length of the dump.
type pgxSnapshot struct {
	conn *pgx.Conn
	tx   pgx.Tx
	id   string
}

// ExportSnapshot connects to the source with the same parameters the libpq tools
// use (host, port, user, password, TLS mode, connect timeout) and exports the
// snapshot of a REPEATABLE READ transaction. Only a REMOTE source is supported:
// a local source is reached by the tools through peer auth as the postgres OS
// user, which an in-process connection cannot do. Any failure (no remote, a
// pooler in transaction mode, a server that refuses to export) is returned so the
// caller can fall back to counting after the dump. Errors never carry the password.
func (e *engine) ExportSnapshot(ctx context.Context, conn ConnInfo, database string) (Snapshot, error) {
	if conn.Local() {
		return nil, core.ValidationError("snapshots are only taken on remote sources")
	}
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(snapshotDSN(conn, database))
	if err != nil {
		return nil, core.ValidationError("cannot build the snapshot connection to %s", conn.Redacted())
	}
	cfg.Password = conn.Password
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, core.ExecError("snapshot connection to %s failed: %s", conn.Redacted(), e.scrubText(conn, err.Error()))
	}
	tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		closeConn(c)
		return nil, core.ExecError("snapshot transaction on %s failed: %s", conn.Redacted(), e.scrubText(conn, err.Error()))
	}
	var id string
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_export_snapshot()").Scan(&id); err != nil {
		closeConn(c)
		return nil, core.ExecError("exporting a snapshot on %s failed: %s", conn.Redacted(), e.scrubText(conn, err.Error()))
	}
	return &pgxSnapshot{conn: c, tx: tx, id: id}, nil
}

// snapshotDSN renders the keyword/value connection string for the snapshot
// session. Values are single-quoted with libpq escaping so no host, user or
// database name can inject an extra keyword. The password is NOT included: it is
// set on the parsed config directly.
func snapshotDSN(conn ConnInfo, database string) string {
	q := func(v string) string {
		return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
	}
	port := conn.Port
	if port == "" {
		port = "5432"
	}
	parts := []string{
		"host=" + q(conn.Host),
		"port=" + q(port),
		"dbname=" + q(database),
		"sslmode=" + q(effectiveRemoteSSLMode(conn.SSLMode)),
		"connect_timeout=" + strconv.Itoa(remoteConnectTimeoutSecs),
		"application_name='indiepg-migrate'",
	}
	if conn.User != "" {
		parts = append(parts, "user="+q(conn.User))
	}
	return strings.Join(parts, " ")
}

func (s *pgxSnapshot) ID() string { return s.id }

// RowCounts lists and counts the user BASE TABLEs inside the exported snapshot,
// using the same table set as engine.RowCountsByTable.
func (s *pgxSnapshot) RowCounts(ctx context.Context) (map[string]int64, error) {
	for _, stmt := range []string{pinEncodingSQL, pinLocalSQL, rowSecurityOffSQL} {
		if _, err := s.tx.Exec(ctx, stmt); err != nil {
			return nil, core.ExecError("preparing the source snapshot for counting failed").Wrap(err)
		}
	}
	var raw string
	if err := s.tx.QueryRow(ctx, tableListSQL).Scan(&raw); err != nil {
		return nil, core.ExecError("listing tables in the source snapshot failed").Wrap(err)
	}
	listed, err := parseTableList(raw)
	if err != nil {
		return nil, err
	}
	byTable, err := countTables(listed, func(t listedTable) (int64, error) {
		tag, err := s.conn.PgConn().CopyTo(ctx, io.Discard, "COPY "+copyTarget(t)+" TO STDOUT "+copyAsStored)
		if err != nil {
			return 0, core.ExecError("counting %s.%s in the source snapshot failed", t.Schema, t.Name).Wrap(err)
		}
		return tag.RowsAffected(), nil
	})
	if err != nil {
		return nil, err
	}
	return flattenRowCounts(byTable), nil
}

// Close rolls the read-only transaction back and closes the connection on a
// detached, bounded context so a cancelled job still releases the source session.
func (s *pgxSnapshot) Close() {
	if s.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshotCloseTimeout)
	defer cancel()
	_ = s.tx.Rollback(ctx)
	_ = s.conn.Close(ctx)
	s.conn = nil
}

func closeConn(c *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), snapshotCloseTimeout)
	defer cancel()
	_ = c.Close(ctx)
}
