package dbadmin

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// Schema is the version of the JSON answer. Fields may be added under the same
// number; removing or changing one needs a new number.
const Schema = 1

// CodeInProgress means that the database is marked as still being created, by a
// run that is working on it or that was interrupted. The passwords of that run
// are still needed: creating the database again with them finishes it.
const CodeInProgress core.Code = "in_progress"

func inProgress(database string) error {
	return &core.Error{Code: CodeInProgress, Message: fmt.Sprintf("database %q is still being created", database),
		Hint: "keep its passwords; if nothing is working on it any more, create it again with them to finish it"}
}

// Envelope is the answer of every operation, and the JSON object the command
// line prints.
type Envelope[T any] struct {
	Schema   int
	OK       bool
	Command  string
	Changed  bool // something was changed; always false in a dry run
	DryRun   bool
	Data     *T
	Steps    []dbmodel.Step
	Warnings []string
	Confirm  *Confirm
	Error    *Problem
}

// Confirm names the value the real run needs, and why it asks for one.
type Confirm struct {
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

// Problem is a failure in the answer.
type Problem struct {
	Code    core.Code `json:"code"`
	Message string    `json:"message"`
	Hint    string    `json:"hint"`
}

// MarshalJSON writes empty lists and an empty data object instead of null, so
// that a script can walk them without checking first.
func (e Envelope[T]) MarshalJSON() ([]byte, error) {
	var data any = struct{}{}
	if e.Data != nil {
		data = e.Data
	}
	return json.Marshal(struct {
		Schema   int            `json:"schema"`
		OK       bool           `json:"ok"`
		Command  string         `json:"command"`
		Changed  bool           `json:"changed"`
		DryRun   bool           `json:"dry_run"`
		Data     any            `json:"data"`
		Steps    []dbmodel.Step `json:"steps"`
		Warnings []string       `json:"warnings"`
		Confirm  *Confirm       `json:"confirm"`
		Error    *Problem       `json:"error"`
	}{e.Schema, e.OK, e.Command, e.Changed, e.DryRun, data, list(e.Steps), list(e.Warnings), e.Confirm, e.Error})
}

// Failure is the answer when an operation could not even be started.
func Failure(command string, dryRun bool, err error) Envelope[struct{}] {
	return Envelope[struct{}]{Schema: 1, Command: command, DryRun: dryRun, Error: problem(err)}
}

func list[E any](in []E) []E {
	if in == nil {
		return []E{}
	}
	return in
}

// DatabaseView is one database and whether the pooler serves it.
type DatabaseView struct {
	dbmodel.Database
	Pooled bool `json:"pooled"`
}

// ListItem is a DatabaseView without the two fields that need a connection to
// every database.
type ListItem struct {
	dbmodel.Database
	Pooled bool `json:"pooled"`

	// These hide the fields of the same JSON name in Database.
	NoAppSchemas *struct{} `json:"app_schemas,omitempty"`
	NoReadAccess *struct{} `json:"read_access,omitempty"`
}

// PoolerInfo says whether the pooler is on, and where.
type PoolerInfo struct {
	Enabled bool `json:"enabled"`
	Port    int  `json:"port"`
}

// ListData is the answer of List.
type ListData struct {
	Databases []ListItem `json:"databases"`
	Pooler    PoolerInfo `json:"pooler"`
}

// Connection says how to reach a database. There is no host: the server does
// not know under which address apps reach it.
type Connection struct {
	Port       int  `json:"port"`
	PoolerPort *int `json:"pooler_port"` // nil when the pooler is off
	PoolSize   *int `json:"pool_size"`   // nil when the database is not pooled
}

// Backup is the last good backup. Backups always cover the whole server.
type Backup struct {
	Scope         string     `json:"scope"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	LastType      *string    `json:"last_type"`
}

// ShowData is the answer of Show.
type ShowData struct {
	Database   DatabaseView `json:"database"`
	Connection Connection   `json:"connection"`
	Backup     Backup       `json:"backup"`
}

// CreateData is the answer of Create.
type CreateData struct {
	Database        DatabaseView           `json:"database"`
	Connection      Connection             `json:"connection"`
	Pool            *pgbouncer.PoolPreview `json:"pool"`
	CredentialsFile *string                `json:"credentials_file"`
}

// UpdateData is the answer of Update.
type UpdateData struct {
	Database   DatabaseView           `json:"database"`
	Connection Connection             `json:"connection"`
	Pool       *pgbouncer.PoolPreview `json:"pool"`
}

// ReadonlyData is the answer of AddReadonly. Pooled says whether the login may
// use the pooler.
type ReadonlyData struct {
	Database        string  `json:"database"`
	Login           string  `json:"login"`
	Pooled          bool    `json:"pooled"`
	CredentialsFile *string `json:"credentials_file"`

	// Usable: Postgres has the new login with its password and all its rights.
	Usable bool `json:"-"`
}

// RotateData is the answer of Rotate. Sessions counts the open connections,
// which keep working with the old password; nil if it could not be read.
type RotateData struct {
	Login           string   `json:"login"`
	Pooled          bool     `json:"pooled"`
	Databases       []string `json:"databases"`
	Sessions        *int     `json:"sessions"`
	CredentialsFile *string  `json:"credentials_file"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// problem turns an error into its public form. Codes outside the documented set
// become the nearest documented one.
func problem(err error) *Problem {
	code := core.CodeOf(err)
	switch code {
	case core.CodeValidation, core.CodeSafety, core.CodeExec, core.CodeNotFound,
		core.CodeConflict, core.CodePartial, core.CodeInternal, oplock.CodeBusy, CodeInProgress:
	case core.CodeOwnership, core.CodeLocked:
		code = core.CodeConflict
	default:
		code = core.CodeInternal
	}
	message := strings.TrimPrefix(err.Error(), string(core.CodeOf(err))+": ")
	return &Problem{Code: code, Message: message, Hint: hintOf(err)}
}

// hintOf returns the outermost hint in the chain.
func hintOf(err error) string {
	for err != nil {
		var e *core.Error
		if !errors.As(err, &e) {
			return ""
		}
		if e.Hint != "" {
			return e.Hint
		}
		err = e.Unwrap()
	}
	return ""
}

var verifierPattern = regexp.MustCompile(`SCRAM-SHA-256\$[^\s'"]+`)

// scrub removes passwords and verifiers from text. Nothing should put them
// there; this is the last line of defence before a terminal, a log or the audit
// page.
func scrub(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return verifierPattern.ReplaceAllString(text, "[redacted]")
}

// scrubError returns err unchanged unless it holds a secret. Then the chain is
// cut off, because every link of it could repeat the text.
func scrubError(err error, secrets []string) error {
	text, hint := err.Error(), hintOf(err)
	if scrub(text, secrets) == text && scrub(hint, secrets) == hint {
		return err
	}
	text = strings.TrimPrefix(text, string(core.CodeOf(err))+": ")
	return &core.Error{Code: core.CodeOf(err), Message: scrub(text, secrets), Hint: scrub(hint, secrets)}
}
