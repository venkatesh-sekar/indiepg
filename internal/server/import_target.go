package server

import (
	"context"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// describe looks up the local database that has this name now.
func (s *Server) describe(ctx context.Context, name string) (pg.DatabaseIdentity, error) {
	if s.describeDatabase != nil {
		return s.describeDatabase(ctx, name)
	}
	return s.pg.DescribeDatabase(ctx, name)
}

// admitImportTarget refuses an import into a database that is not an app's own.
// Whatever is in a template turns up in every database created later, and the
// maintenance database is what the panel itself connects to. If Postgres cannot be
// asked right now, the import's worker asks again, see confirmImportTarget.
func (s *Server) admitImportTarget(ctx context.Context, name string) error {
	if err := refuseSystemDatabase(name, pg.DatabaseIdentity{}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dropoffPrecheckTimeout)
	defer cancel()
	db, err := s.describe(ctx, name)
	if err != nil {
		s.log.Warn("could not look at the target of an import yet; its worker checks it", "database", name, "err", err)
		return nil
	}
	if err := s.refuseTemporary(ctx, name, db.OID); err != nil {
		return err
	}
	return refuseSystemDatabase(name, db)
}

// confirmImportTarget is the same check right before a worker writes: the target
// may have become a template since, and here no answer means no.
func (s *Server) confirmImportTarget(ctx context.Context, name string) error {
	db, err := s.describe(ctx, name)
	if err != nil {
		return core.InternalError("cannot check database %q before importing into it", name).Wrap(err)
	}
	if err := s.refuseTemporary(ctx, name, db.OID); err != nil {
		return err
	}
	return refuseSystemDatabase(name, db)
}

const ownTargetHint = "import into a database of its own; the panel creates it if it does not exist"

// refuseTemporary refuses a database that another import has on record under a name of its
// own. Any other database with such a name belongs to an app.
func (s *Server) refuseTemporary(ctx context.Context, name string, oid uint32) error {
	made, err := listMade(ctx, s.store)
	if err != nil {
		return err
	}
	if migrate.Temporary(made, name, oid) {
		return core.ValidationError("database %q belongs to another import and cannot be the target of this one", name).WithHint(ownTargetHint)
	}
	return nil
}

func refuseSystemDatabase(name string, db pg.DatabaseIdentity) error {
	switch {
	case name == "postgres" || name == "template0" || name == "template1":
		return core.ValidationError("database %q belongs to PostgreSQL itself and cannot be the target of an import", name).WithHint(ownTargetHint)
	case admin.TemporaryDatabase(name):
		return core.ValidationError("database name %q is kept for indiepg's own temporary databases and cannot be the target of an import", name).WithHint(ownTargetHint)
	case db.Template:
		return core.ValidationError("database %q is a template for new databases and cannot be the target of an import", name).WithHint(ownTargetHint)
	}
	return nil
}

// approvedUpload serves the description of an upload as it was when the import was
// started. The importer compares the dump with the checksum in it, so what is
// restored is what was there when the operator pressed Start, even if the source
// uploads again.
type approvedUpload struct {
	migrate.DropTransport
	metaKey string
	meta    []byte
}

func (u approvedUpload) StatObject(ctx context.Context, key string) (int64, bool, error) {
	if key == u.metaKey {
		return int64(len(u.meta)), true, nil
	}
	return u.DropTransport.StatObject(ctx, key)
}

func (u approvedUpload) GetObjectLimited(ctx context.Context, key string, limit int64) ([]byte, error) {
	if key == u.metaKey && int64(len(u.meta)) <= limit {
		return append([]byte(nil), u.meta...), nil
	}
	return u.DropTransport.GetObjectLimited(ctx, key, limit)
}
