package dbadmin

import (
	"regexp"
	"slices"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// maxDatabaseName leaves room for "_readonly" within Postgres's 63 characters.
const maxDatabaseName = 54

var newNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// reserved reports a name that nothing new may get. Whether something that exists
// belongs to Postgres or indiepg is a question for admin.ReservedRole and
// admin.ReservedDatabase: the panel has always allowed such names.
func reserved(name string) bool {
	return name == "postgres" || name == "template0" || name == "template1" ||
		strings.HasPrefix(name, "indiepg") || strings.HasPrefix(name, "pg_")
}

func checkNewName(what, name string, longest int) error {
	switch {
	case !newNamePattern.MatchString(name):
		return core.ValidationError("%s name %q: use lower-case letters, digits and _, and do not start with a digit", what, name)
	case len(name) > longest:
		return core.ValidationError("%s name %q is longer than %d characters", what, name, longest)
	case reserved(name):
		return core.ValidationError("%s name %q is reserved", what, name)
	}
	return core.ValidateIdentifier(name, what)
}

// checkExisting refuses system databases. Other names are taken as they are: the
// database may come from elsewhere and have a name indiepg would not give.
func checkExisting(database string) error {
	if database == "" {
		return core.ValidationError("a database name is required")
	}
	if admin.ReservedDatabase(database) {
		return core.NewSafetyError("change a system database", nil, "database %q belongs to Postgres or indiepg", database)
	}
	return nil
}

func checkLimit(limit *int) error {
	if limit != nil && (*limit == 0 || *limit < -1) {
		return core.ValidationError("connection limit %d: use a positive number, or none (-1)", *limit)
	}
	return nil
}

func checkExtensionNames(names []string) error {
	if slices.Contains(names, "") {
		return core.ValidationError("an extension name is empty")
	}
	return nil
}

// checkPassword validates a new password and remembers it, so that it is kept
// out of everything the job returns. key is what the caller knows it as.
func (j *job) checkPassword(key string, pw dbmodel.Password) error {
	j.secrets = append(j.secrets, pw.Reveal())
	if err := core.ValidateNewPassword(pw.Reveal()); err != nil {
		return core.ValidationError("password %q: %s", key, err.Error())
	}
	return nil
}

func unique(names []string) []string {
	var out []string
	for _, n := range names {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}
