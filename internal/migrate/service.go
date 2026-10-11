package migrate

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// DefaultTTL is the fallback session lifetime when CreateSession is given a
// non-positive ttl. Sessions are short-lived by design: the dump is deleted as
// soon as the import is verified or the session fails, and SweepExpiredSessions
// removes anything left under the shared prefix once it expires.
const DefaultTTL = 2 * time.Hour

// sessionFile is the object name (under the per-code prefix) of the coordinating
// session document.
const sessionFile = "session.json"

// ObjectStore is the minimal S3 surface the session coordination needs. It
// mirrors identity.ObjectStore semantics: GetObject returns a *core.Error with
// CodeNotFound when the key is absent. minio-go is adapted to this in
// internal/backup; tests use a fake.
type ObjectStore interface {
	GetObject(ctx context.Context, key string) ([]byte, error)
	PutObject(ctx context.Context, key string, data []byte) error
	DeleteObject(ctx context.Context, key string) error
}

// Service drives migration sessions over an S3 ObjectStore. It owns the key
// layout, JSON (de)serialization, expiry enforcement on read, and the state
// transitions persisted back to S3. Heavy data movement (pg_dump/pg_restore)
// is shelled out through the Runner; the pure coordination logic lives here.
type Service struct {
	os     ObjectStore
	runner exec.Runner
	log    *core.Logger
	// now is overridable in tests; defaults to time.Now.
	now func() time.Time
}

// NewService builds a Service over the given object store and command runner.
func NewService(os ObjectStore, runner exec.Runner, log *core.Logger) *Service {
	if log == nil {
		log = core.Discard()
	}
	return &Service{os: os, runner: runner, log: log, now: time.Now}
}

// ObjectStore returns the underlying S3 object store the Service coordinates
// over. The server passes it to the Orchestrator so the ssh-less SOURCE/TARGET
// workers can upload/download the dump through the same client the session
// documents use. It is never nil on a Service built by NewService.
func (s *Service) ObjectStore() ObjectStore {
	return s.os
}

// SessionKey returns the S3 key of the coordinating document for a code:
// pg-migrations/sessions/<code>/session.json.
func SessionKey(code string) string {
	return SessionPrefix + "/" + code + "/" + sessionFile
}

// DumpKey returns the S3 key under which a session's dump is stored:
// pg-migrations/sessions/<code>/dump.bin.
func DumpKey(code string) string {
	return SessionPrefix + "/" + code + "/dump.bin"
}

// sessionDir returns the per-code prefix (with trailing slash) for cleanup.
func sessionDir(code string) string {
	return SessionPrefix + "/" + code + "/"
}

// CreateSession (TARGET role) mints a new code, writes the initial waiting
// document to S3, and returns it. A non-positive ttl uses DefaultTTL.
func (s *Service) CreateSession(ctx context.Context, database string, ttl time.Duration) (*MigrationSession, error) {
	if database == "" {
		return nil, core.ValidationError("database is required to create a migration session")
	}
	if err := core.ValidateIdentifier(database, "database"); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}

	now := s.now().UTC()
	sess := &MigrationSession{
		Code:      GenerateCode(),
		Database:  database,
		Status:    StatusWaiting,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	data, err := marshalSession(sess)
	if err != nil {
		return nil, err
	}
	if err := s.os.PutObject(ctx, SessionKey(sess.Code), data); err != nil {
		return nil, core.InternalError("failed to write migration session %s", sess.Code).Wrap(err)
	}
	s.log.InfoCtx(ctx, "migration session created", "code", sess.Code, "database", database, "expires_at", sess.ExpiresAt)
	return sess, nil
}

// GetSession reads and parses a session document by code. If the document is
// absent it returns a *core.Error CodeNotFound. If the wall clock has passed
// the session's expiry and the session is not already terminal, the returned
// session has Status StatusExpired (the stored object is left untouched; callers
// that wish to persist the expiry should UpdateSession).
func (s *Service) GetSession(ctx context.Context, code string) (*MigrationSession, error) {
	if code == "" {
		return nil, core.ValidationError("session code is required")
	}
	data, err := s.os.GetObject(ctx, SessionKey(code))
	if err != nil {
		if core.CodeOf(err) == core.CodeNotFound {
			return nil, core.NotFoundError("migration session %s not found", code).Wrap(err)
		}
		return nil, core.InternalError("failed to read migration session %s", code).Wrap(err)
	}
	sess, err := unmarshalSession(data)
	if err != nil {
		return nil, err
	}
	// Surface expiry on read so live states do not look importable past the
	// deadline. Terminal states are reported as-is.
	if !sess.Status.IsTerminal() && sess.IsExpired(s.now().UTC()) {
		sess.Status = StatusExpired
	}
	return sess, nil
}

// UpdateSession persists a session document back to S3. It validates the code
// is present; callers are responsible for having applied a legal CanTransition
// before calling. The session is normalized to UTC timestamps on write.
func (s *Service) UpdateSession(ctx context.Context, sess *MigrationSession) error {
	if sess == nil {
		return core.ValidationError("session is nil")
	}
	if sess.Code == "" {
		return core.ValidationError("session has no code")
	}
	data, err := marshalSession(sess)
	if err != nil {
		return err
	}
	if err := s.os.PutObject(ctx, SessionKey(sess.Code), data); err != nil {
		return core.InternalError("failed to update migration session %s", sess.Code).Wrap(err)
	}
	return nil
}

// Transition applies a legal state-machine edge to the session and persists it.
// It returns a *core.Error CodeConflict if from->to is not a legal edge. This is
// the safe way to advance a session: it refuses illegal jumps before writing.
func (s *Service) Transition(ctx context.Context, sess *MigrationSession, to Status) error {
	if sess == nil {
		return core.ValidationError("session is nil")
	}
	if !CanTransition(sess.Status, to) {
		return core.ConflictError("illegal session transition %q -> %q", sess.Status, to).
			WithHint("the session is not in a state that allows this action")
	}
	sess.Status = to
	// An exported dump gives the target a full TTL to import it, counted from the
	// moment it became importable rather than from session creation (the export
	// itself may have used most of the original window). Never shortened.
	if to == StatusExported {
		if fresh := s.now().UTC().Add(DefaultTTL); fresh.After(sess.ExpiresAt) {
			sess.ExpiresAt = fresh
		}
	}
	return s.UpdateSession(ctx, sess)
}

// CleanupSession deletes a session's coordinating document and its dump. It is
// best-effort and idempotent: a missing object is not an error. Errors other
// than not-found are returned (wrapped) for the first failing delete.
func (s *Service) CleanupSession(ctx context.Context, code string) error {
	if code == "" {
		return core.ValidationError("session code is required")
	}
	keys := []string{DumpKey(code), SessionKey(code)}
	for _, key := range keys {
		if err := s.os.DeleteObject(ctx, key); err != nil {
			if core.CodeOf(err) == core.CodeNotFound {
				continue
			}
			return core.InternalError("failed to delete %s for session %s", key, code).Wrap(err)
		}
	}
	s.log.InfoCtx(ctx, "migration session cleaned up", "code", code, "prefix", sessionDir(code))
	return nil
}

// DeleteDump deletes a session's dump object (the full plaintext database) but
// keeps the small session document, so the other panel can still read the
// session's final status until the expiry sweep removes it. A missing dump is
// not an error.
func (s *Service) DeleteDump(ctx context.Context, code string) error {
	if code == "" {
		return core.ValidationError("session code is required")
	}
	if err := s.os.DeleteObject(ctx, DumpKey(code)); err != nil && core.CodeOf(err) != core.CodeNotFound {
		return core.InternalError("failed to delete dump for session %s", code).Wrap(err)
	}
	return nil
}

// ObjectLister is the optional listing surface SweepExpiredSessions needs. It
// returns every key under prefix with its last-modified time. The S3 adapter in
// internal/backup implements it.
type ObjectLister interface {
	ListObjects(ctx context.Context, prefix string) (map[string]time.Time, error)
}

// SweepExpiredSessions deletes the objects of every session under SessionPrefix
// whose document says it has expired, plus orphans (a dump or document with no
// readable session document) whose newest object is older than DefaultTTL. It
// lists the bucket rather than trusting local records, so it also reclaims
// leftovers from the other panel or from a crash. It is best-effort: per-session
// failures are logged and retried on the next sweep; only a listing failure is
// returned. It returns how many sessions it cleaned up.
func (s *Service) SweepExpiredSessions(ctx context.Context) (int, error) {
	lister, ok := s.os.(ObjectLister)
	if !ok {
		return 0, core.InternalError("migration session sweep needs an object store that can list keys")
	}
	objs, err := lister.ListObjects(ctx, SessionPrefix+"/")
	if err != nil {
		return 0, core.InternalError("failed to list migration sessions").Wrap(err)
	}
	// Group keys by session code, keeping each session's newest modification time.
	newest := map[string]time.Time{}
	for key, mod := range objs {
		code, _, ok := strings.Cut(strings.TrimPrefix(key, SessionPrefix+"/"), "/")
		if !ok || code == "" {
			continue
		}
		if cur, seen := newest[code]; !seen || mod.After(cur) {
			newest[code] = mod
		}
	}
	codes := make([]string, 0, len(newest))
	for code := range newest {
		codes = append(codes, code)
	}
	sort.Strings(codes)

	now := s.now().UTC()
	swept := 0
	for _, code := range codes {
		var expired bool
		data, err := s.os.GetObject(ctx, SessionKey(code))
		switch {
		case err == nil:
			if sess, perr := unmarshalSession(data); perr == nil {
				expired = sess.IsExpired(now)
			} else {
				expired = now.Sub(newest[code]) >= DefaultTTL
			}
		case core.CodeOf(err) == core.CodeNotFound:
			expired = now.Sub(newest[code]) >= DefaultTTL
		default:
			s.log.Warn("could not read migration session during sweep; will retry", "code", code, "err", err)
			continue
		}
		if !expired {
			continue
		}
		if err := s.CleanupSession(ctx, code); err != nil {
			s.log.Warn("could not delete expired migration session; will retry", "code", code, "err", err)
			continue
		}
		swept++
	}
	return swept, nil
}

// marshalSession serializes a session, normalizing timestamps to UTC so the
// stored document always uses RFC3339Nano UTC (Go's time.Time JSON encoding is
// RFC3339Nano; UTC keeps it unambiguous across panels).
func marshalSession(sess *MigrationSession) ([]byte, error) {
	cp := *sess
	cp.CreatedAt = cp.CreatedAt.UTC()
	cp.ExpiresAt = cp.ExpiresAt.UTC()
	data, err := json.MarshalIndent(&cp, "", "  ")
	if err != nil {
		return nil, core.InternalError("failed to encode migration session %s", sess.Code).Wrap(err)
	}
	return data, nil
}

// unmarshalSession parses a session document, returning a *core.Error on
// malformed JSON.
func unmarshalSession(data []byte) (*MigrationSession, error) {
	var sess MigrationSession
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, core.InternalError("malformed migration session document").Wrap(err)
	}
	return &sess, nil
}
