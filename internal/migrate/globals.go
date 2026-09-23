package migrate

import (
	"strings"
)

// panelAdminRole mirrors pg.AdminRole (see panelReadOnlyRole for why migrate
// does not import internal/pg).
const panelAdminRole = "indiepg_admin"

// protectedGlobalsRoles are the local roles a cluster migration must never let
// the source's globals redefine: the bootstrap superuser (its password is what
// local tooling uses) and the panel's own roles (their attributes and
// memberships ARE the read-only boundary).
var protectedGlobalsRoles = map[string]bool{
	"postgres":        true,
	panelReadOnlyRole: true,
	panelAdminRole:    true,
}

// globalsSegment is one piece of a pg_dumpall -g script: either an SQL statement
// (through its terminating ';') or passthrough text (whitespace, comments, psql
// meta-commands such as \restrict) that is always kept verbatim.
type globalsSegment struct {
	text string
	stmt bool
}

// splitGlobals splits a pg_dumpall -g script into segments. It understands what
// that output contains: single-quoted strings (a doubled quote escapes; E-prefixed
// strings also take backslash escapes), double-quoted identifiers (a doubled
// quote escapes), -- line comments, and
// psql backslash meta-commands on their own line. pg_dumpall -g does not emit
// dollar-quoted bodies or block comments. Concatenating the segments reproduces
// the input exactly.
func splitGlobals(sql string) []globalsSegment {
	var segs []globalsSegment
	i, n := 0, len(sql)
	for i < n {
		// Passthrough run: whitespace, whole-line comments, and meta-commands.
		start := i
		for i < n {
			c := sql[i]
			switch {
			case c == ' ' || c == '\t' || c == '\n' || c == '\r':
				i++
				continue
			case c == '-' && i+1 < n && sql[i+1] == '-', c == '\\':
				for i < n && sql[i] != '\n' {
					i++
				}
				continue
			}
			break
		}
		if i > start {
			segs = append(segs, globalsSegment{text: sql[start:i]})
		}
		if i >= n {
			break
		}
		// Statement: runs to the first ';' outside quotes/comments (or EOF).
		start = i
		for i < n {
			c := sql[i]
			switch {
			case c == '\'':
				escapes := isEscapeStringStart(sql, i)
				i++
				for i < n {
					if escapes && sql[i] == '\\' {
						i += 2
						continue
					}
					if sql[i] == '\'' {
						if i+1 < n && sql[i+1] == '\'' {
							i += 2
							continue
						}
						break
					}
					i++
				}
				i++
			case c == '"':
				i++
				for i < n {
					if sql[i] == '"' {
						if i+1 < n && sql[i+1] == '"' {
							i += 2
							continue
						}
						break
					}
					i++
				}
				i++
			case c == '-' && i+1 < n && sql[i+1] == '-':
				for i < n && sql[i] != '\n' {
					i++
				}
			case c == ';':
				i++
				segs = append(segs, globalsSegment{text: sql[start:i], stmt: true})
				start = -1
			default:
				i++
			}
			if start < 0 {
				break
			}
		}
		if start >= 0 {
			if i > n {
				i = n
			}
			segs = append(segs, globalsSegment{text: sql[start:i], stmt: true})
		}
	}
	return segs
}

// globalsToken is a lexical token of one statement: a bare word (case-folded,
// as Postgres folds unquoted identifiers and keywords), a quoted identifier
// (exact), or other punctuation. String literals and comments are skipped.
type globalsToken struct {
	val    string
	quoted bool
}

func tokenizeStatement(stmt string) []globalsToken {
	var toks []globalsToken
	i, n := 0, len(stmt)
	for i < n {
		c := stmt[i]
		switch {
		case c == '\'':
			escapes := isEscapeStringStart(stmt, i)
			if escapes && len(toks) > 0 && !toks[len(toks)-1].quoted && toks[len(toks)-1].val == "e" {
				toks = toks[:len(toks)-1] // the E prefix was lexed as a word
			}
			i++
			for i < n {
				if escapes && stmt[i] == '\\' {
					i += 2
					continue
				}
				if stmt[i] == '\'' {
					if i+1 < n && stmt[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
		case c == '"':
			var b strings.Builder
			i++
			for i < n {
				if stmt[i] == '"' {
					if i+1 < n && stmt[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					break
				}
				b.WriteByte(stmt[i])
				i++
			}
			i++
			toks = append(toks, globalsToken{val: b.String(), quoted: true})
		case c == '-' && i+1 < n && stmt[i+1] == '-':
			for i < n && stmt[i] != '\n' {
				i++
			}
		case isWordByte(c):
			start := i
			for i < n && (isWordByte(stmt[i]) || stmt[i] == '$') {
				i++
			}
			toks = append(toks, globalsToken{val: strings.ToLower(stmt[start:i])})
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		default:
			toks = append(toks, globalsToken{val: string(c)})
			i++
		}
	}
	return toks
}

// isEscapeStringStart reports whether the quote at s[i] opens an E'…' string
// (a lone E/e word immediately before it), in which backslash escapes apply.
func isEscapeStringStart(s string, i int) bool {
	return i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') && (i < 2 || !isWordByte(s[i-2]))
}

func isWordByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c >= 0x80
}

// isKeyword reports whether tok is the unquoted keyword kw.
func isKeyword(toks []globalsToken, i int, kw string) bool {
	return i >= 0 && i < len(toks) && !toks[i].quoted && toks[i].val == kw
}

// statementTouchesProtected reports whether a globals statement names a
// protected role in any position that would change that role or what it can
// do: CREATE/ALTER/COMMENT ON the role, GRANT … TO it, GRANT it TO others,
// ownership handed to a panel role, and so on. The ONLY references tolerated
// are ones that change nothing about the protected role:
//   - the grantor in "GRANTED BY x" (just records who granted a membership),
//   - a database name in "IN DATABASE x" (per-database role settings),
//   - "OWNER [TO] postgres" (the bootstrap superuser owning e.g. a tablespace).
func statementTouchesProtected(toks []globalsToken) bool {
	for i, t := range toks {
		if !protectedGlobalsRoles[t.val] {
			continue
		}
		if isKeyword(toks, i-2, "granted") && isKeyword(toks, i-1, "by") {
			continue
		}
		if isKeyword(toks, i-2, "in") && isKeyword(toks, i-1, "database") {
			continue
		}
		if t.val == "postgres" && (isKeyword(toks, i-1, "owner") ||
			(isKeyword(toks, i-2, "owner") && isKeyword(toks, i-1, "to"))) {
			continue
		}
		return true
	}
	return false
}

// filterGlobals removes from a pg_dumpall -g script every statement that would
// redefine a protected local role (postgres, indiepg_readonly, indiepg_admin):
// their CREATE/ALTER ROLE lines (passwords, SUPERUSER, settings), comments,
// memberships granted to or from them, and privileges granted to them. Every
// other statement, comment, and psql meta-command is kept byte-for-byte. It is
// a pure function so the security boundary is exhaustively unit-testable.
func filterGlobals(sql string) string {
	var b strings.Builder
	for _, seg := range splitGlobals(sql) {
		if seg.stmt && statementTouchesProtected(tokenizeStatement(seg.text)) {
			continue
		}
		b.WriteString(seg.text)
	}
	return b.String()
}

// globalsCreatedRoles returns, in script order, the names of the roles a
// pg_dumpall -g script creates (CREATE ROLE / CREATE USER), with unquoted names
// case-folded as Postgres would.
func globalsCreatedRoles(sql string) []string {
	var out []string
	for _, seg := range splitGlobals(sql) {
		if !seg.stmt {
			continue
		}
		toks := tokenizeStatement(seg.text)
		if len(toks) >= 3 && isKeyword(toks, 0, "create") &&
			(isKeyword(toks, 1, "role") || isKeyword(toks, 1, "user")) {
			out = append(out, toks[2].val)
		}
	}
	return out
}
