package migrate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// Everything an import makes on this server is written down outside Postgres, by its
// object ID and together with the import that made it. Only what fits both is ever used
// again, undone or removed. A name proves nothing: anybody can have taken it since.

// Kinds of made objects.
const (
	MadeRole     = "role"
	MadeDatabase = "database"
	// MadeOriginal is a database that an import set aside and that stays, because the one
	// that took its place is in use.
	MadeOriginal = "original"
	// MadeEmpty is a database with nothing in it that an import replaced. Its name is
	// random, and the panel removes it once the import is done: PostgreSQL writes out
	// everything that was just imported before it drops a database, which can take minutes
	// on a hard disk.
	MadeEmpty = "empty"
	// MadeContents is what an import put into a database that was here before and that it
	// fills in place. Name and ID are those of the database, which is never the import's.
	MadeContents = "contents"
)

// MadeObject is one entry of the list.
type MadeObject struct {
	MigrationID int64
	// Token is random. It is in the name of a database until that has been recorded, and in
	// the comment of a role until the import is complete, so that something made just
	// before a stop, whose ID is not known yet, is still recognised.
	Token   string
	Kind    string
	Name    string
	OID     uint32 // 0 until it is known
	Cluster string // see PgEngine.ClusterID
	Source  string // the server the import read from
	// Done is set for a database that was verified and opened while the import goes on, and
	// for a role right before its mark is taken off at the end.
	Done bool
	// At is when the entry was made.
	At time.Time
}

// MadeObjects are the rows of the state database as package migrate uses them.
func MadeObjects(rows []store.ImportObject) []MadeObject {
	out := make([]MadeObject, len(rows))
	for i, o := range rows {
		out[i] = MadeObject{MigrationID: o.MigrationID, Token: o.Token, Kind: o.Kind, Name: o.Name,
			OID: uint32(o.OID), Cluster: o.Cluster, Source: o.Source, Done: o.Done, At: o.CreatedAt}
	}
	return out
}

// MadeLedger is an optional Recorder extension that keeps the list of made objects.
type MadeLedger interface {
	// RecordMade adds or updates the entry with the same token, kind and name, and makes
	// this import the only one that has the object.
	RecordMade(ctx context.Context, m MadeObject) error
	ListMade(ctx context.Context) ([]MadeObject, error)
	ForgetMade(ctx context.Context, m MadeObject) error
	// PendingSwaps lists the databases that unfinished imports set aside, apart from those
	// of this import.
	PendingSwaps(ctx context.Context) ([]SwapRecord, error)
}

// importDBPrefix names a database that an import has just created, until its ID is on
// record. DropExact gives a database such a name too, right before removing it.
const importDBPrefix = "indiepg_import_"

var importDBRE = regexp.MustCompile(`^indiepg_import_([0-9a-f]{16})$`)

func newToken() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", core.InternalError("cannot make a random name").Wrap(err)
	}
	return hex.EncodeToString(b), nil
}

func (m MadeObject) same(o MadeObject) bool {
	return m.Token == o.Token && m.Kind == o.Kind && m.Name == o.Name
}

// recordMade writes an entry down. Without that nothing may be made.
func (o *Orchestrator) recordMade(ctx context.Context, m MadeObject) error {
	if o.ledger == nil {
		return nil
	}
	if err := o.ledger.RecordMade(ctx, m); err != nil {
		return core.InternalError("could not record what this import makes").Wrap(err)
	}
	return nil
}

func (o *Orchestrator) forgetMade(ctx context.Context, m MadeObject) {
	if o.ledger == nil || m.Token == "" {
		return
	}
	if err := o.ledger.ForgetMade(ctx, m); err != nil {
		o.log.Warn("could not take an entry off the list of what imports made", "kind", m.Kind, "name", m.Name, "error", err)
	}
}

// listMade returns the entries that are about this server.
func (o *Orchestrator) listMade(ctx context.Context, tgt ConnInfo) ([]MadeObject, error) {
	if o.ledger == nil {
		return nil, nil
	}
	made, err := o.ledger.ListMade(ctx)
	if err != nil || len(made) == 0 {
		return nil, err
	}
	cluster, err := o.engine.ClusterID(ctx, tgt)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(made, func(m MadeObject) bool { return m.Cluster != cluster }), nil
}

// earlierCopy returns the entry of the database that has this name now, if a stopped
// import made it and it is still that import's: one it had finished, or a copy that was
// never finished and that nobody could use since. An original that is still set aside has
// to be settled first, so that is an error.
func (o *Orchestrator) earlierCopy(ctx context.Context, tgt ConnInfo, name string) (*MadeObject, error) {
	if o.ledger == nil {
		return nil, nil
	}
	pending, err := o.ledger.PendingSwaps(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range pending {
		if p.Name == name {
			return nil, core.ConflictError("an earlier import of %s was stopped and its original is still set aside as %s; nothing was changed",
				core.QuoteIdent(name), core.QuoteIdent(p.Backup)).
				WithHint("the panel puts it back as soon as PostgreSQL answers; try again in a minute, and look at the notes of the earlier import if this stays")
		}
	}
	made, err := o.listMade(ctx, tgt)
	if err != nil || len(made) == 0 {
		return nil, err
	}
	id, err := o.engine.DatabaseIdentity(ctx, tgt, name)
	if err != nil || !id.Exists {
		return nil, err
	}
	m := findMade(made, MadeDatabase, id.OID)
	if m == nil || !m.Done && id.Open {
		return nil, nil
	}
	return m, nil
}

// settleEarlier removes an unfinished copy of a stopped import, which this one is about
// to make anew. Any other database stays.
func (o *Orchestrator) settleEarlier(ctx context.Context, tgt ConnInfo, name string) error {
	m, err := o.earlierCopy(ctx, tgt, name)
	if err != nil || m == nil || m.Done {
		return err
	}
	if err := o.engine.DropExact(ctx, tgt, name, m.OID); err != nil {
		return carryStderr(core.ExecError("the unfinished copy %s of a stopped import could not be removed", core.QuoteIdent(name)), err).Wrap(err)
	}
	o.forgetMade(ctx, *m)
	o.note(fmt.Sprintf("%s was an unfinished copy of a stopped import. It was removed and made anew.", core.QuoteIdent(name)))
	return nil
}

func findMade(made []MadeObject, kind string, oid uint32) *MadeObject {
	for i := range made {
		if oid != 0 && made[i].Kind == kind && made[i].OID == oid {
			return &made[i]
		}
	}
	return nil
}

// beginOwn announces the database this import is about to create. The caller creates it
// under the returned name, which only this import knows, and nameOwn closes it to
// everyone, puts it on record with its ID and only then gives it its real name. So neither
// a stop nor somebody who takes the name in between leaves a doubt whose it is.
func (o *Orchestrator) beginOwn(ctx context.Context, tgt ConnInfo, sw *targetSwap) (tmp string, err error) {
	token, err := newToken()
	if err != nil {
		return "", err
	}
	sw.made = MadeObject{Token: token, Kind: MadeDatabase, Name: sw.name, Source: o.source}
	if o.ledger != nil {
		if sw.made.Cluster, err = o.engine.ClusterID(ctx, tgt); err != nil {
			return "", err
		}
	}
	if err := o.recordMade(ctx, sw.made); err != nil {
		return "", err
	}
	sw.created, sw.current = true, importDBPrefix+token
	return sw.current, nil
}

// beginFilling puts on record that this import is about to fill a database that was here
// before. If it is stopped, the record says that part of the import can be in there.
func (o *Orchestrator) beginFilling(ctx context.Context, tgt ConnInfo, sw *targetSwap) error {
	if o.ledger == nil {
		return nil
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	id, err := o.engine.DatabaseIdentity(ctx, tgt, sw.name)
	if err != nil {
		return err
	}
	m := MadeObject{Token: token, Kind: MadeContents, Name: sw.name, OID: id.OID, Source: o.source}
	if m.Cluster, err = o.engine.ClusterID(ctx, tgt); err != nil {
		return err
	}
	if err := o.recordMade(ctx, m); err != nil {
		return err
	}
	sw.made = m // commitTarget and rollbackTarget forget it
	return nil
}

// FilledNote says what a stopped or failed import can have left in a database that was
// here before it.
func FilledNote(name string) string {
	return fmt.Sprintf("%s was here before this import and was filled in place, so part of the import can be in it. Before you try again, empty it or choose Replace",
		core.QuoteIdent(name))
}

// trial runs a check that restores into a database of its own. That one is on record
// before it exists, under a name only this import knows, so a stop leaves nothing unknown.
func (o *Orchestrator) trial(ctx context.Context, tgt ConnInfo, check func(name string) error) error {
	token, err := newToken()
	if err != nil {
		return err
	}
	m := MadeObject{Token: token, Kind: MadeDatabase, Name: importDBPrefix + token, Source: o.source}
	if o.ledger != nil {
		if m.Cluster, err = o.engine.ClusterID(ctx, tgt); err != nil {
			return err
		}
	}
	if err := o.recordMade(ctx, m); err != nil {
		return err
	}
	if err := check(m.Name); err != nil {
		return err
	}
	if id, err := o.engine.DatabaseIdentity(ctx, tgt, m.Name); err == nil && !id.Exists {
		o.forgetMade(ctx, m)
	} // else Leftovers finds it
	return nil
}

// dropOwn drops exactly the database this import created, whatever its name is now.
func (o *Orchestrator) dropOwn(ctx context.Context, tgt ConnInfo, sw *targetSwap) error {
	name, id, err := sw.current, DBIdentity{}, error(nil)
	if sw.oid == 0 { // stopped before the ID was read; the random name proves it then
		id, err = o.engine.DatabaseIdentity(ctx, tgt, name)
	} else {
		name, id, err = o.engine.DatabaseByOID(ctx, tgt, sw.oid)
	}
	if err != nil {
		return err
	}
	if id.Exists {
		if err := o.engine.DropExact(ctx, tgt, name, id.OID); err != nil {
			return err
		}
	} else if sw.oid == 0 {
		return nil // PostgreSQL may still be creating it: Leftovers looks again
	}
	o.forgetMade(ctx, sw.made)
	return nil
}

// dropOriginal removes the original that a verified import has replaced. One that held
// nothing is only shut and gets a random name and an entry here; the panel drops it later,
// because the drop waits until the disk has everything that was just imported. The name
// comes first: RecoverSwap knows an original that has such a name, if the import stops now.
func (o *Orchestrator) dropOriginal(ctx context.Context, tgt ConnInfo, sw *targetSwap) error {
	if !sw.empty || o.ledger == nil {
		return o.engine.DropExact(ctx, tgt, sw.backup, sw.original)
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	if err := o.engine.RenameShut(ctx, tgt, sw.backup, importDBPrefix+token, sw.original); err != nil {
		return err
	}
	return o.recordMade(ctx, MadeObject{Token: token, Kind: MadeEmpty, Name: sw.name, OID: sw.original, Cluster: sw.made.Cluster, Source: o.source})
}

// nameOwn records the database that was created as tmp and gives it its real name.
func (o *Orchestrator) nameOwn(ctx context.Context, tgt ConnInfo, sw *targetSwap, tmp string) error {
	id, err := o.engine.DatabaseIdentity(ctx, tgt, tmp)
	if err != nil {
		return err
	}
	if !id.Exists {
		return core.InternalError("database %s is missing right after it was created", core.QuoteIdent(tmp))
	}
	sw.oid, sw.made.OID, sw.current = id.OID, id.OID, tmp
	if err := o.engine.CloseDatabase(ctx, tgt, tmp); err != nil {
		return err
	}
	if err := o.recordMade(ctx, sw.made); err != nil {
		return err
	}
	if err := o.journalSwapCreated(ctx, sw); err != nil {
		return err
	}
	if err := o.engine.RenameExact(ctx, tgt, tmp, sw.name, id.OID); err != nil {
		if other, derr := o.engine.DatabaseIdentity(ctx, tgt, sw.name); derr == nil && other.Exists && other.OID != id.OID {
			return core.ConflictError("database %s was created on this server by someone else during the import; it was left as it is", core.QuoteIdent(sw.name))
		}
		return err
	}
	sw.current = sw.name
	return nil
}

// letIn runs the step that opens a verified database to its logins. When its answer is
// lost, the database itself tells whether it is open: from then on apps write to it, and
// the import is done and must not be undone.
func (o *Orchestrator) letIn(ctx context.Context, tgt ConnInfo, sw *targetSwap, open func() error) error {
	err := open()
	if err == nil || sw.oid == 0 {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
	defer cancel()
	for {
		_, id, lerr := o.engine.DatabaseByOID(ctx, tgt, sw.oid)
		if lerr == nil && id.Open {
			o.log.Warn("a database was opened, although the command reported an error", "database", sw.name, "error", err)
			return nil
		}
		if lerr == nil {
			return err
		}
		select {
		case <-ctx.Done():
			sw.unsure = true
			return err
		case <-time.After(time.Second):
		}
	}
}

// openOwn lets the logins into a database this import made, now that it is verified. A
// server import keeps it on the list until all of it is done; else it is forgotten.
func (o *Orchestrator) openOwn(ctx context.Context, tgt ConnInfo, sw *targetSwap, keep bool) error {
	if sw == nil || sw.oid == 0 {
		return nil
	}
	if err := o.letIn(ctx, tgt, sw, func() error { return o.engine.OpenDatabase(ctx, tgt, sw.name, sw.opening) }); err != nil {
		return carryStderr(core.ExecError("could not open database %s to its logins", core.QuoteIdent(sw.name)), err).Wrap(err)
	}
	if !keep {
		return nil // commitTarget forgets it
	}
	sw.made.Done = true
	// Apps use it from here on, so neither a failed entry nor a full disk may undo it.
	// Without the entry a repeat finds an open database, which it leaves alone too.
	if err := o.recordMade(context.WithoutCancel(ctx), sw.made); err != nil {
		o.log.Warn("could not note that an imported database is done", "database", sw.name, "error", err)
	}
	return nil
}

// Leftover is a database that a stopped import made and did not finish, or an original
// it set aside (MadeOriginal).
type Leftover struct {
	MadeObject
	// Current is the name it has now.
	Current string
	// Open is true when somebody let logins in since: then it is theirs.
	Open bool
}

// lateCreate is how long a database may still appear whose creation was cut short:
// PostgreSQL finishes a CREATE DATABASE even when nobody waits for it any more.
const lateCreate = time.Hour

// Leftovers finds what stopped imports made and did not finish. running tells which
// imports are still at work. gone are the entries whose object no longer exists.
func Leftovers(ctx context.Context, engine PgEngine, conn ConnInfo, made []MadeObject, running func(int64) bool) (left []Leftover, gone []MadeObject, err error) {
	if len(made) == 0 {
		return nil, nil, nil
	}
	cluster, err := engine.ClusterID(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range made {
		if m.Kind != MadeDatabase && m.Kind != MadeOriginal && m.Kind != MadeEmpty || m.Done || running(m.MigrationID) {
			continue
		}
		if m.Cluster != cluster {
			gone = append(gone, m)
			continue
		}
		name, id := "", DBIdentity{}
		if m.OID == 0 {
			name = importDBPrefix + m.Token
			id, err = engine.DatabaseIdentity(ctx, conn, name)
		} else {
			name, id, err = engine.DatabaseByOID(ctx, conn, m.OID)
		}
		switch {
		case err != nil:
			return nil, nil, err
		case !id.Exists && m.OID == 0 && time.Since(m.At) < lateCreate:
		case !id.Exists, m.Kind == MadeOriginal && name != ReplacedName(m.Name) && !importDBRE.MatchString(name), // renamed: somebody took it back
			m.Kind == MadeEmpty && !m.ownName(name):
			gone = append(gone, m)
		default:
			m.OID = id.OID
			l := Leftover{MadeObject: m, Current: name}
			// One without its real name was not verified, whoever could get into it.
			l.Open = id.Open && !l.Nameless() && m.Kind == MadeDatabase
			left = append(left, l)
		}
	}
	return left, gone, nil
}

// Nameless reports whether the copy never got its real name, so nobody can miss it.
func (l Leftover) Nameless() bool { return l.ownName(l.Current) }

// ownName reports whether the recorded database goes by a name that an import gave it for
// a moment. An app's database can look like that too, and keeps such a name when it is
// imported: that one is its real name.
func (m MadeObject) ownName(current string) bool {
	return current == importDBPrefix+m.Token || current != m.Name && importDBRE.MatchString(current)
}

// Temporary reports whether the database that has this name and object ID now is on the
// list as one that an import made or is removing, under a name of its own. Only the list
// tells: an app may have a database with such a name.
func Temporary(made []MadeObject, name string, oid uint32) bool {
	return slices.ContainsFunc(made, func(m MadeObject) bool {
		return (m.Kind == MadeDatabase || m.Kind == MadeOriginal || m.Kind == MadeEmpty) && m.ownName(name) &&
			(m.OID == oid && oid != 0 || m.OID == 0 && name == importDBPrefix+m.Token)
	})
}

// sourceKey names the server an import reads from: by its own identifier, else by its
// address.
func (o *Orchestrator) sourceKey(ctx context.Context, src ConnInfo) string {
	if id, err := o.engine.ClusterID(ctx, src); err == nil && id != "" {
		sys, _, _ := strings.Cut(id, "/")
		return "system " + sys
	}
	return "address " + src.Host + ":" + src.Port
}

// noteEventTriggers says which event triggers a trusted import left switched off.
func (o *Orchestrator) noteEventTriggers(database string, off []string) {
	if len(off) > 0 {
		o.note(fmt.Sprintf("These event triggers in %s are switched off, because what they call would run with the rights of whoever changes the schema, "+
			"a superuser included: %s. Read them, then switch them on as a superuser if you need them (ALTER EVENT TRIGGER ... ENABLE).",
			core.QuoteIdent(database), listUpTo(off, maxListedRoles)))
	}
}

// roleComment is the comment on a role that an unfinished import added.
func roleComment(token string) string { return roleMarkPrefix + token }

// ownRoles finds the roles that stopped imports from the same source added here, by
// object ID, or by mark if that isn't known, with their tokens. planRoles checks that nobody
// changed them since. dbs is extended by the databases that those
// imports finished: a role that is used there is used by nobody else.
func (o *Orchestrator) ownRoles(ctx context.Context, tgt ConnInfo, server ServerRoles, dbs []string) (map[string]string, []string, error) {
	made, err := o.listMade(ctx, tgt)
	if err != nil {
		return nil, nil, err
	}
	own := map[string]string{}
	dbs = slices.Clone(dbs)
	for _, m := range made {
		if m.Source != o.source {
			continue
		}
		switch r, here := server.Roles[m.Name]; {
		case m.Kind == MadeDatabase && m.OID == 0: // stopped before it could note the ID
			dbs = append(dbs, importDBPrefix+m.Token)
		case m.Kind == MadeDatabase:
			name, id, err := o.engine.DatabaseByOID(ctx, tgt, m.OID)
			if err != nil {
				return nil, nil, err
			}
			if id.Exists {
				dbs = append(dbs, name)
			}
		case m.Kind == MadeRole && here && (r.Comment == roleComment(m.Token) && m.OID == 0 || m.OID == r.OID && m.OID != 0):
			own[m.Name] = m.Token
		}
	}
	return own, dbs, nil
}

// When recordRoles is called.
const (
	rolesPlanned  = iota // before they are added, with the token they are marked with
	rolesAdded           // with their IDs; what was not added is forgotten
	rolesFinished        // before their marks are taken off
)

// recordRoles puts the roles of the plan on record.
func (o *Orchestrator) recordRoles(ctx context.Context, tgt ConnInfo, plan *rolePlan, stage int) error {
	if o.ledger == nil || len(plan.made) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
	defer cancel()
	cluster, err := o.engine.ClusterID(ctx, tgt)
	if err != nil {
		return err
	}
	server, err := o.engine.ServerRoles(ctx, tgt)
	if err != nil {
		return err
	}
	made, err := o.ledger.ListMade(ctx)
	if err != nil {
		return err
	}
	for _, r := range plan.made {
		m := MadeObject{Token: plan.tokens[r], Kind: MadeRole, Name: r, Cluster: cluster, Source: o.source}
		here := server.Roles[r]
		if e := findMade(made, MadeRole, here.OID); e != nil && e.same(m) && e.Done {
			continue // a stopped try had finished it
		}
		if here.Comment == roleComment(m.Token) {
			m.OID, m.Done = here.OID, stage == rolesFinished
		} else if stage != rolesPlanned {
			o.forgetMade(ctx, m)
			continue
		}
		if err := o.recordMade(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// importDone takes what the finished server import made off the list, along with what
// stopped tries of it did: nothing is left that a repeat would have to recognise.
func (o *Orchestrator) importDone(ctx context.Context, tgt ConnInfo) {
	made, err := o.listMade(ctx, tgt)
	if err != nil {
		o.log.Warn("could not clear the list of what this import made", "error", err)
		return
	}
	for _, m := range made {
		if m.Source == o.source && (m.Kind == MadeRole || m.Done) {
			o.forgetMade(ctx, m)
		}
	}
}
