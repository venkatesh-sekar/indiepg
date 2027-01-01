// Package dbmodel holds the plain types shared by the layers that manage
// databases: internal/pg (SQL), internal/dbadmin (rules) and the callers.
package dbmodel

import "log/slog"

// State says how far an app database has got, and whether it is ours.
type State string

const (
	StateAbsent  State = "absent"  // none of the names exists
	StatePartial State = "partial" // ours, creation did not finish
	StateReady   State = "ready"   // ours, complete
	StateForeign State = "foreign" // a name exists without our marker
)

// Password is a plaintext password. It never prints, logs or marshals itself.
type Password string

const redacted = "[redacted]"

func (Password) String() string               { return redacted }
func (Password) GoString() string             { return redacted }
func (Password) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Password) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Reveal returns the plaintext. Only the verifier code and the credentials
// file writer may call it.
func (p Password) Reveal() string { return string(p) }

// AppSpec names one app database and its three roles.
type AppSpec struct {
	Database        string
	Owner           string
	App             string
	Readonly        string
	AppSchemas      bool // the app login may create schemas (CREATE ON DATABASE)
	ConnectionLimit *int // nil leaves it alone, -1 is unlimited
	Extensions      []string
}

// AppPasswords carries both login passwords.
type AppPasswords struct{ App, Readonly Password }

// AppStatus is what InspectApp found.
type AppStatus struct {
	State    State
	Foreign  []string // "role x", "database y": present and not ours
	Missing  []string // step names still to do, in order
	Mismatch []string // logins whose stored verifier does not match the given password
}

// Step is one thing done, or in a preview, one thing that would be done.
type Step struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
	Status string `json:"status"` // done, unchanged, planned, failed, skipped
}

// Login describes one login role as seen from a database.
type Login struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"` // app, readonly, other
	Managed bool   `json:"managed"`
	Exists  bool   `json:"-"`
	ID      string `json:"-"` // of the server and the role; no other login ever has it
	Refused string `json:"-"` // why its password may not be changed; empty if it may
	// Verifier is what Postgres stores of its password.
	Verifier Password `json:"-"`
}

// ReadCoverage says how much of a database one read-only login can read.
type ReadCoverage struct {
	Login           string   `json:"login"`
	Relations       int      `json:"relations"`
	Unreadable      int      `json:"unreadable"`
	Schemas         []string `json:"unreadable_schemas"`
	CreatorsMissing []string `json:"creators_without_defaults"`
	// DefinerFunctions are functions the login may call that run with the rights
	// of their owner. They can write even though the login itself cannot.
	DefinerFunctions []string `json:"definer_functions"`
	// More says what else the login can do besides reading, for a warning.
	More []string `json:"-"`
}

// Database is the detail of one database.
type Database struct {
	Name            string         `json:"name"`
	Owner           string         `json:"owner"`
	State           State          `json:"state"`
	SizeBytes       int64          `json:"size_bytes"`
	ConnectionLimit int            `json:"connection_limit"`
	Connections     int            `json:"connections"`
	PublicConnect   bool           `json:"public_connect"`
	AppSchemas      bool           `json:"app_schemas"`
	Extensions      []string       `json:"extensions"`
	Logins          []Login        `json:"logins"`
	ReadAccess      []ReadCoverage `json:"read_access"`
}

// Deletion is what deleting a database would do, as shown before it is done.
type Deletion struct {
	Database string `json:"database"`
	// Exists is false if only logins or a pooler entry of an unfinished deletion
	// are left.
	Exists      bool               `json:"exists"`
	Connections []LoginConnections `json:"connections"`
	// DeleteLogins are the roles indiepg made for exactly this database and that
	// are used for nothing else, KeepLogins the others that belong to it.
	DeleteLogins []string    `json:"delete_logins"`
	KeepLogins   []KeptLogin `json:"keep_logins"`

	// OID is the object id of the database, 0 if it is gone. Whoever confirms the
	// deletion repeats it, so that a later database of that name is safe.
	OID    uint32   `json:"oid"`
	System string   `json:"-"` // identifies the server
	Marked []string `json:"-"` // of DeleteLogins, those an unfinished deletion left
}

// LoginConnections counts the open connections of one login.
type LoginConnections struct {
	Login string `json:"login"`
	Count int    `json:"count"`
}

// KeptLogin is a role that stays when a database is deleted. Reason completes a
// sentence that starts with its name.
type KeptLogin struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}
