package store

import (
	"context"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// ImportObject is a role or a database that an unfinished import made (see
// migrate.MadeObject).
type ImportObject struct {
	MigrationID int64
	Token       string
	Kind        string
	Name        string
	OID         int64
	Cluster     string
	Source      string
	Done        bool
	CreatedAt   time.Time
}

// RecordImportObject adds or updates the row with the same token, kind and name. Once the
// object ID is known, every other row about the same object goes: it has one import only.
func (s *Store) RecordImportObject(ctx context.Context, o ImportObject) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.InternalError("record import object").Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if o.OID != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM import_objects
			WHERE kind = ? AND cluster = ? AND oid = ? AND NOT (token = ? AND name = ?)`,
			o.Kind, o.Cluster, o.OID, o.Token, o.Name); err != nil {
			return core.InternalError("record import object").Wrap(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO import_objects (migration_id, token, kind, name, oid, cluster, source, done, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (token, kind, name) DO UPDATE SET migration_id = excluded.migration_id, oid = excluded.oid,
			cluster = excluded.cluster, source = excluded.source, done = excluded.done`,
		o.MigrationID, o.Token, o.Kind, o.Name, o.OID, o.Cluster, o.Source, boolToInt(o.Done), nowRFC3339()); err != nil {
		return core.InternalError("record import object").Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return core.InternalError("record import object").Wrap(err)
	}
	return nil
}

// ForgetImportObject deletes a row. One that is already gone is not an error.
func (s *Store) ForgetImportObject(ctx context.Context, token, kind, name string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM import_objects WHERE token = ? AND kind = ? AND name = ?`,
		token, kind, name); err != nil {
		return core.InternalError("forget import object").Wrap(err)
	}
	return nil
}

// ListImportObjects returns every row, oldest first.
func (s *Store) ListImportObjects(ctx context.Context) ([]ImportObject, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT migration_id, token, kind, name, oid, cluster, source, done, created_at FROM import_objects ORDER BY id`)
	if err != nil {
		return nil, core.InternalError("list import objects").Wrap(err)
	}
	defer rows.Close()
	var out []ImportObject
	for rows.Next() {
		var o ImportObject
		var done int
		var at string
		if err := rows.Scan(&o.MigrationID, &o.Token, &o.Kind, &o.Name, &o.OID, &o.Cluster, &o.Source, &done, &at); err != nil {
			return nil, core.InternalError("scan import object").Wrap(err)
		}
		o.Done = done != 0
		if o.CreatedAt, err = parseTime(at); err != nil {
			return nil, core.InternalError("scan import object").Wrap(err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, core.InternalError("iterate import objects").Wrap(err)
	}
	return out, nil
}
