package core

import (
	"strings"
)

// MaxIdentifierLength is Postgres's hard limit on identifier length (bytes).
const MaxIdentifierLength = 63

// reservedWords are Postgres reserved words plus a handful of non-reserved but
// dangerous-as-names words. A validated identifier may not equal any of these
// (case-insensitively); quoting still happens regardless, this is a usability
// guard against confusing names.
var reservedWords = map[string]struct{}{
	"all": {}, "analyse": {}, "analyze": {}, "and": {}, "any": {}, "array": {},
	"as": {}, "asc": {}, "asymmetric": {}, "authorization": {}, "between": {},
	"both": {}, "case": {}, "cast": {}, "check": {}, "collate": {}, "column": {},
	"constraint": {}, "create": {}, "current_catalog": {}, "current_date": {},
	"current_role": {}, "current_schema": {}, "current_time": {},
	"current_timestamp": {}, "current_user": {}, "default": {}, "deferrable": {},
	"desc": {}, "distinct": {}, "do": {}, "else": {}, "end": {}, "except": {},
	"false": {}, "fetch": {}, "for": {}, "foreign": {}, "from": {}, "grant": {},
	"group": {}, "having": {}, "in": {}, "initially": {}, "intersect": {},
	"into": {}, "lateral": {}, "leading": {}, "limit": {}, "localtime": {},
	"localtimestamp": {}, "not": {}, "null": {}, "offset": {}, "on": {}, "only": {},
	"or": {}, "order": {}, "placing": {}, "primary": {}, "references": {},
	"returning": {}, "select": {}, "session_user": {}, "some": {}, "symmetric": {},
	"table": {}, "then": {}, "to": {}, "trailing": {}, "true": {}, "union": {},
	"unique": {}, "user": {}, "using": {}, "variadic": {}, "when": {}, "where": {},
	"window": {}, "with": {},
	// Non-reserved but problematic as object names.
	"database": {}, "index": {}, "password": {}, "role": {}, "schema": {},
	"sequence": {}, "trigger": {}, "type": {}, "view": {}, "owner": {},
	"public": {}, "template": {},
}

// ValidateIdentifier checks that value is a syntactically valid, non-reserved
// PostgreSQL identifier suitable for use as a database, role, schema, or table
// name. kind is used only in error messages (e.g. "database", "role").
//
// Rules: 1..63 chars, must start with a letter or underscore, may contain only
// ASCII letters, digits, and underscores, and must not be a reserved word.
//
// Note: this is a usability/defense gate. Code that builds SQL must STILL call
// QuoteIdent — never interpolate a validated identifier raw.
func ValidateIdentifier(value, kind string) error {
	if kind == "" {
		kind = "identifier"
	}
	if value == "" {
		return ValidationError("%s name cannot be empty", kind).
			WithHint("provide a valid name")
	}
	if len(value) > MaxIdentifierLength {
		return ValidationError("%s name exceeds maximum length (%d > %d)", kind, len(value), MaxIdentifierLength)
	}
	for i, r := range value {
		first := i == 0
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case !first && r >= '0' && r <= '9':
		default:
			return ValidationError("invalid %s name %q", kind, value).
				WithHint("must start with a letter or underscore and contain only letters, digits, and underscores")
		}
	}
	if _, bad := reservedWords[strings.ToLower(value)]; bad {
		return ValidationError("%q is a PostgreSQL reserved word", value).
			WithHint("choose a different name, e.g. " + value + "_db")
	}
	return nil
}

// ValidateCatalogName checks a name that refers to an EXISTING object read
// back from the catalog (a database, schema, or table being browsed). Unlike
// ValidateIdentifier — which gates names the panel *creates* — this must
// accept anything Postgres itself allows as a quoted identifier: reserved
// words ("user", "public"), mixed case, hyphens, spaces, unicode. A migrated
// or externally-created database legitimately contains such names.
//
// It only rejects what can never be a live identifier: empty, longer than
// Postgres's 63-byte limit, or containing NUL/control characters. Callers
// must STILL bind the name as a query parameter or pass it through QuoteIdent
// — this gate is not an injection defense, the quoting/binding is.
func ValidateCatalogName(value, kind string) error {
	if kind == "" {
		kind = "identifier"
	}
	if value == "" {
		return ValidationError("%s name cannot be empty", kind).
			WithHint("provide a name")
	}
	if len(value) > MaxIdentifierLength {
		return ValidationError("%s name exceeds maximum length (%d > %d)", kind, len(value), MaxIdentifierLength)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return ValidationError("invalid %s name", kind).
				WithHint("control characters are not allowed")
		}
	}
	return nil
}

// IsValidIdentifier reports whether value passes ValidateIdentifier.
func IsValidIdentifier(value string) bool {
	return ValidateIdentifier(value, "identifier") == nil
}

// ValidateExtensionName validates a PostgreSQL extension name. Unlike a bare SQL
// identifier (ValidateIdentifier), an extension name maps to an on-disk control
// file name and may legally contain hyphens — the canonical example is the
// contrib module "uuid-ossp". The rules are otherwise the same as
// ValidateIdentifier: 1..63 chars, start with a letter or underscore, and
// thereafter only ASCII letters, digits, underscores, and hyphens.
//
// Reserved words are NOT rejected: extension names live in their own namespace
// (pg_available_extensions), not the identifier namespace. As with
// ValidateIdentifier this is a usability/defense gate; the name must STILL be
// passed through QuoteIdent before reaching SQL.
func ValidateExtensionName(value string) error {
	if value == "" {
		return ValidationError("extension name cannot be empty").
			WithHint("provide a valid name")
	}
	if len(value) > MaxIdentifierLength {
		return ValidationError("extension name exceeds maximum length (%d > %d)", len(value), MaxIdentifierLength)
	}
	for i, r := range value {
		first := i == 0
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case !first && r >= '0' && r <= '9':
		case !first && r == '-':
		default:
			return ValidationError("invalid extension name %q", value).
				WithHint("must start with a letter or underscore and contain only letters, digits, underscores, and hyphens")
		}
	}
	return nil
}

// QuoteIdent returns value as a safely double-quoted SQL identifier, doubling
// any embedded double quotes. It always wraps in quotes so the result is valid
// even for mixed-case or otherwise non-bare identifiers.
//
// QuoteIdent does not validate; pair it with ValidateIdentifier where the input
// is operator-supplied. It never fails, so it is safe to use when building SQL.
func QuoteIdent(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// QuoteQualified quotes a dotted, qualified name (e.g. schema.table) part by
// part: QuoteQualified("public", "users") == `"public"."users"`. Empty parts
// are skipped, so QuoteQualified("", "users") == `"users"`.
func QuoteQualified(parts ...string) string {
	quoted := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		quoted = append(quoted, QuoteIdent(p))
	}
	return strings.Join(quoted, ".")
}

// QuoteLiteral returns value as a safely single-quoted SQL string literal,
// doubling embedded single quotes. If value contains a backslash it is emitted
// using the E” escape-string syntax with backslashes doubled, matching
// PostgreSQL's quote_literal semantics.
func QuoteLiteral(value string) string {
	if strings.Contains(value, `\`) {
		escaped := strings.ReplaceAll(value, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `'`, `''`)
		return "E'" + escaped + "'"
	}
	return "'" + strings.ReplaceAll(value, `'`, `''`) + "'"
}

// LibpqDBName renders a database name for a libpq tool's -d flag (psql,
// pg_dump, pg_restore). libpq treats a -d value that contains "=" or starts with
// a postgres:// URI as a whole connection string, so a (legal) database name
// like "a=b" would otherwise be parsed as connection parameters instead of
// naming the database. Such names are wrapped as dbname='...' with libpq's
// quoting; every other name passes through as is.
func LibpqDBName(name string) string {
	if !strings.Contains(name, "=") && !strings.HasPrefix(name, "postgresql://") && !strings.HasPrefix(name, "postgres://") {
		return name
	}
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "dbname='" + r.Replace(name) + "'"
}
