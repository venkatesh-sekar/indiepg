package store

import (
	"context"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// BeginMigrationSwap journals an overwrite swap just before its original is
// renamed aside. A leftover row for the same (migration, target) pair — which a
// migration never produces twice — is replaced.
func (s *Store) BeginMigrationSwap(ctx context.Context, sw MigrationSwap) error {
	if _, err := s.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO migration_swaps
			(migration_id, target_database, replaced_database, original_oid, created_oid, created_at)
		VALUES (?, ?, ?, ?, 0, ?)`,
		sw.MigrationID, sw.TargetDatabase, sw.ReplacedDatabase, sw.OriginalOID, nowRFC3339()); err != nil {
		return core.InternalError("journal migration swap").Wrap(err)
	}
	return nil
}

// SetMigrationSwapCreated records the OID of the database the import created
// under the swap's target name. A missing row is an error: the swap was never
// journaled, so recovery could not prove the database is the import's own.
func (s *Store) SetMigrationSwapCreated(ctx context.Context, migrationID int64, target string, oid int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE migration_swaps SET created_oid = ?
		WHERE migration_id = ? AND target_database = ?`, oid, migrationID, target)
	if err != nil {
		return core.InternalError("journal created database").Wrap(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return core.InternalError("journal created database rows affected").Wrap(err)
	}
	if n == 0 {
		return core.NotFoundError("no journaled swap for %q in migration %d", target, migrationID)
	}
	return nil
}

// EndMigrationSwap forgets a swap that was committed, rolled back, or recovered.
// Deleting a row that is already gone is not an error.
func (s *Store) EndMigrationSwap(ctx context.Context, migrationID int64, target string) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM migration_swaps WHERE migration_id = ? AND target_database = ?`,
		migrationID, target); err != nil {
		return core.InternalError("end migration swap").Wrap(err)
	}
	return nil
}

// ListMigrationSwaps returns every journaled swap, oldest first.
func (s *Store) ListMigrationSwaps(ctx context.Context) ([]MigrationSwap, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, migration_id, target_database, replaced_database, original_oid, created_oid, created_at
		FROM migration_swaps ORDER BY id`)
	if err != nil {
		return nil, core.InternalError("list migration swaps").Wrap(err)
	}
	defer rows.Close()
	var out []MigrationSwap
	for rows.Next() {
		var sw MigrationSwap
		var created string
		if err := rows.Scan(&sw.ID, &sw.MigrationID, &sw.TargetDatabase, &sw.ReplacedDatabase,
			&sw.OriginalOID, &sw.CreatedOID, &created); err != nil {
			return nil, core.InternalError("scan migration swap").Wrap(err)
		}
		if sw.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, core.InternalError("iterate migration swaps").Wrap(err)
	}
	return out, nil
}

// AppendMigrationNote appends note to a migration's error text (separated by
// "; "), so a failed job's record says what startup recovery did about it. An
// empty note, or one the error already carries (recovery that retries on every
// start reaches the same verdict each time), is a no-op.
func (s *Store) AppendMigrationNote(ctx context.Context, id int64, note string) error {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil
	}
	m, err := s.GetMigration(ctx, id)
	if err != nil {
		return err
	}
	if strings.Contains(m.Error, note) {
		return nil
	}
	if m.Error == "" {
		m.Error = note
	} else {
		m.Error += "; " + note
	}
	return s.UpdateMigration(ctx, *m)
}
