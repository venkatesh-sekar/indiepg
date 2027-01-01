package migrate

import (
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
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

// sessionRoleKeywords name whichever role runs the statement. The replay runs as
// the local superuser, so ALTER ROLE CURRENT_USER (and the like) would redefine
// postgres itself: any statement using one is treated as touching a protected role.
var sessionRoleKeywords = map[string]bool{
	"current_user": true,
	"current_role": true,
	"session_user": true,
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
//
// CURRENT_USER / CURRENT_ROLE / SESSION_USER anywhere count as touching one
// (see sessionRoleKeywords).
func statementTouchesProtected(toks []globalsToken) bool {
	for i, t := range toks {
		if !t.quoted && sessionRoleKeywords[t.val] {
			return true
		}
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

// privilegedRoleAttrs are the role attributes a migrated role never keeps. Each
// one lets a role step outside its own databases: SUPERUSER bypasses every check
// (and runs programs as the postgres OS user), REPLICATION streams the whole
// cluster's data, BYPASSRLS ignores row-level security, and CREATEROLE manages
// other roles — on PostgreSQL 15 that includes granting itself the predefined
// server-file and server-program roles and changing the password of the panel's
// own (non-superuser) admin role. CREATEDB is deliberately kept: a database a
// role creates is its own and gives it nothing over anyone else's data, and app
// test runners (Rails, Django) create their test databases with it.
var privilegedRoleAttrs = map[string]string{
	"superuser":   "NOSUPERUSER",
	"replication": "NOREPLICATION",
	"bypassrls":   "NOBYPASSRLS",
	"createrole":  "NOCREATEROLE",
}

// isPredefinedRole reports whether a role name is in PostgreSQL's reserved pg_
// namespace. Every predefined role (pg_read_server_files, pg_write_all_data,
// pg_execute_server_program, pg_signal_backend, pg_monitor, ...) is a
// cluster-wide power over other roles' data, files or sessions, and none can be
// created by a user, so no membership in one is carried over.
func isPredefinedRole(name string) bool {
	return strings.HasPrefix(name, "pg_")
}

// globalsRemovals records what sanitizeGlobals took away: per migrated role (in
// script order) the attributes, memberships and parameter privileges it lost,
// and the statements that are not part of a roles-and-tablespaces dump at all.
type globalsRemovals struct {
	roles   []string
	what    map[string][]string
	skipped []string
}

func (r *globalsRemovals) add(role, what string) {
	if r.what == nil {
		r.what = map[string][]string{}
	}
	list, seen := r.what[role]
	if !seen {
		r.roles = append(r.roles, role)
	}
	for _, w := range list {
		if w == what {
			return
		}
	}
	r.what[role] = append(list, what)
}

func (r *globalsRemovals) skip(what string) {
	for _, s := range r.skipped {
		if s == what {
			return
		}
	}
	r.skipped = append(r.skipped, what)
}

// lostMemberships records that every grantee (other than a protected or
// predefined role) lost its membership in every granted role of a dropped GRANT.
func (r *globalsRemovals) lostMemberships(granted, grantees []string) {
	for _, g := range grantees {
		if protectedGlobalsRoles[g] || isPredefinedRole(g) {
			continue
		}
		for _, role := range granted {
			r.add(g, "membership in "+core.QuoteIdent(role))
		}
	}
}

// globalsHeader opens the filtered script, in place of the settings the source
// wrote. They decide how psql and the server split what follows into statements,
// so they must be the ones this package's lexer assumes.
const globalsHeader = `SET default_transaction_read_only = off;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
`

// sanitizeGlobals is the security boundary for replaying a source's pg_dumpall
// -g script as the local superuser. It returns the script with:
//   - every statement that would redefine a protected local role (postgres,
//     indiepg_readonly, indiepg_admin) dropped: their CREATE/ALTER ROLE lines,
//     comments, memberships granted to or from them, and privileges granted to
//     them (see statementTouchesProtected);
//   - the source's own SET statements replaced by globalsHeader;
//   - every statement that is not part of a roles-and-tablespaces dump dropped:
//     only CREATE/ALTER ROLE|USER|GROUP|TABLESPACE, COMMENT ON
//     ROLE|TABLESPACE, and GRANT/REVOKE of memberships or ON TABLESPACE /
//     PARAMETER are kept, and psql meta-commands other than \restrict and
//     \unrestrict are removed;
//   - every membership in a predefined pg_ role (and every CREATE ROLE ... IN
//     ROLE / ROLE / ADMIN naming one) dropped;
//   - every GRANT ... ON PARAMETER dropped (SET / ALTER SYSTEM on a server
//     parameter such as archive_command runs programs as the postgres OS user);
//   - SUPERUSER, REPLICATION, BYPASSRLS and CREATEROLE rewritten to their NO-
//     forms in every CREATE/ALTER ROLE.
//
// Everything else is kept byte-for-byte. The removals say, per role, exactly
// what was taken away, for the operator note.
func sanitizeGlobals(sql string) (string, globalsRemovals) {
	var b strings.Builder
	var rm globalsRemovals
	b.WriteString(globalsHeader)
	for _, seg := range splitGlobals(sql) {
		if !seg.stmt {
			b.WriteString(keepSafeMetaCommands(seg.text, &rm))
			continue
		}
		toks := tokenizeStatement(seg.text)
		if statementTouchesProtected(toks) {
			if granted, grantees, ok := membershipGrant(toks); ok {
				rm.lostMemberships(granted, grantees)
			}
			continue
		}
		if isKeyword(toks, 0, "set") {
			if len(toks) < 2 || !strings.Contains(globalsHeader+"SET escape_string_warning ", "SET "+toks[1].val+" ") {
				rm.skip(leadingWords(toks))
			}
			continue
		}
		if !globalsStatementAllowed(toks) {
			rm.skip(leadingWords(toks))
			continue
		}
		if granted, grantees, ok := membershipGrant(toks); ok {
			if anyPredefined(granted) || anyPredefined(grantees) {
				rm.lostMemberships(granted, grantees)
				continue
			}
		}
		if params, grantees, ok := parameterGrant(toks); ok {
			for _, g := range grantees {
				if !isPredefinedRole(g) {
					for _, p := range params {
						rm.add(g, "privileges on parameter "+p)
					}
				}
			}
			continue
		}
		if members, in, ok := roleMembershipClause(toks); ok {
			rm.lostMemberships(in, members)
			continue
		}
		if isRoleAttrStatement(toks) {
			rewritten, removed := rewriteRoleAttrs(seg.text)
			for _, attr := range removed {
				rm.add(toks[2].val, attr)
			}
			b.WriteString(rewritten)
			continue
		}
		b.WriteString(seg.text)
	}
	return b.String(), rm
}

// keepSafeMetaCommands drops every psql meta-command line from a passthrough
// segment except \restrict / \unrestrict (which pg_dumpall emits precisely to
// stop a hostile source from injecting meta-commands such as \! shell).
func keepSafeMetaCommands(text string, rm *globalsRemovals) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	var b strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, `\`) {
			cmd := strings.Fields(trimmed)[0]
			if cmd != `\restrict` && cmd != `\unrestrict` {
				rm.skip(cmd)
				if strings.HasSuffix(line, "\n") {
					b.WriteByte('\n')
				}
				continue
			}
		}
		b.WriteString(line)
	}
	return b.String()
}

// globalsPunctuation is the only punctuation pg_dumpall -g emits outside string
// literals and quoted names. Anything else is refused because psql would read it
// differently from this package's lexer: a backslash runs a meta-command even
// mid-statement, and $ (dollar quoting) or / (block comments) would let a
// statement psql sees span what the lexer thinks are separate, already-vetted
// statements.
var globalsPunctuation = map[string]bool{",": true, ";": true, "=": true, "(": true, ")": true, ".": true, "-": true}

// globalsStatementAllowed reports whether a statement is one a pg_dumpall -g
// script legitimately contains (see sanitizeGlobals).
func globalsStatementAllowed(toks []globalsToken) bool {
	if len(toks) == 0 || (len(toks) == 1 && toks[0].val == ";") {
		return true
	}
	for _, t := range toks {
		if t.quoted {
			continue
		}
		if !isWordByte(t.val[0]) && !globalsPunctuation[t.val] {
			return false
		}
		// pg_dumpall quotes every name with a $ in it; a bare 1$$ would open a
		// dollar quote for psql.
		if strings.Contains(t.val, "$") {
			return false
		}
	}
	switch {
	case isKeyword(toks, 0, "create") || isKeyword(toks, 0, "alter"):
		return isKeyword(toks, 1, "role") || isKeyword(toks, 1, "user") ||
			isKeyword(toks, 1, "group") || isKeyword(toks, 1, "tablespace")
	case isKeyword(toks, 0, "comment"):
		return isKeyword(toks, 1, "on") && (isKeyword(toks, 2, "role") || isKeyword(toks, 2, "tablespace"))
	case isKeyword(toks, 0, "grant") || isKeyword(toks, 0, "revoke"):
		on := keywordIndex(toks, "on")
		target := keywordIndex(toks, "to")
		if isKeyword(toks, 0, "revoke") {
			target = keywordIndex(toks, "from")
		}
		if target < 0 {
			return false
		}
		if on < 0 || on > target {
			return true // a role membership
		}
		return isKeyword(toks, on+1, "tablespace") || isKeyword(toks, on+1, "parameter")
	}
	return false
}

// keywordIndex returns the index of the first unquoted keyword kw, or -1.
func keywordIndex(toks []globalsToken, kw string) int {
	for i := range toks {
		if isKeyword(toks, i, kw) {
			return i
		}
	}
	return -1
}

// leadingWords renders the first (up to two) words of a statement for a note.
func leadingWords(toks []globalsToken) string {
	var words []string
	for _, t := range toks {
		if t.quoted || !isWordByte(t.val[0]) || len(words) == 2 {
			break
		}
		words = append(words, strings.ToUpper(t.val))
	}
	if len(words) == 0 {
		return "an unrecognised statement"
	}
	return strings.Join(words, " ")
}

// identList collects the role names of a comma-separated list starting at
// toks[i], stopping at the first unquoted keyword in stop (or the end). The
// GROUP noise word of "TO GROUP x" is skipped.
func identList(toks []globalsToken, i int, stop ...string) []string {
	var out []string
	for ; i < len(toks); i++ {
		t := toks[i]
		if !t.quoted {
			if t.val == "," {
				continue
			}
			if t.val == ";" {
				break
			}
			stopped := false
			for _, kw := range stop {
				// A role may be called granted; only GRANTED BY ends the list.
				if t.val == kw && (kw != "granted" || isKeyword(toks, i+1, "by")) {
					stopped = true
				}
			}
			if stopped {
				break
			}
			if t.val == "group" {
				continue
			}
		}
		out = append(out, t.val)
	}
	return out
}

// membershipGrant parses "GRANT role [, ...] TO grantee [, ...] [WITH ...]
// [GRANTED BY ...]" (a role membership, not a privilege: no ON before TO).
func membershipGrant(toks []globalsToken) (granted, grantees []string, ok bool) {
	if !isKeyword(toks, 0, "grant") {
		return nil, nil, false
	}
	to := keywordIndex(toks, "to")
	if to < 0 {
		return nil, nil, false
	}
	if on := keywordIndex(toks, "on"); on >= 0 && on < to {
		return nil, nil, false
	}
	return identList(toks[:to], 1), identList(toks, to+1, "with", "granted"), true
}

// parameterGrant parses "GRANT privilege [, ...] ON PARAMETER name [, ...] TO
// grantee [, ...]" and returns the parameter names and grantees.
func parameterGrant(toks []globalsToken) (params, grantees []string, ok bool) {
	if !isKeyword(toks, 0, "grant") {
		return nil, nil, false
	}
	on, to := keywordIndex(toks, "on"), keywordIndex(toks, "to")
	if on < 0 || to < on || !isKeyword(toks, on+1, "parameter") {
		return nil, nil, false
	}
	var cur strings.Builder
	for _, t := range toks[on+2 : to] {
		if !t.quoted && t.val == "," {
			params = append(params, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteString(t.val)
	}
	if cur.Len() > 0 {
		params = append(params, cur.String())
	}
	return params, identList(toks, to+1, "with", "granted"), true
}

// roleMembershipClause reports a CREATE ROLE|USER|GROUP that names a predefined
// role in one of its role lists (IN ROLE / IN GROUP / ROLE / ADMIN / USER), or an
// ALTER GROUP <predefined role> ADD USER: both are memberships in a predefined
// role spelled another way. CREATE ROLE options never contain any other bare
// identifier (passwords and dates are string literals), so a pg_ name after the
// role's own name can only be such a list member. It returns the roles that
// would have gained the memberships and the predefined roles named.
func roleMembershipClause(toks []globalsToken) (members, in []string, ok bool) {
	if len(toks) < 3 {
		return nil, nil, false
	}
	if isKeyword(toks, 0, "create") && (isKeyword(toks, 1, "role") || isKeyword(toks, 1, "user") || isKeyword(toks, 1, "group")) {
		for _, t := range toks[3:] {
			if isPredefinedRole(t.val) {
				in = append(in, t.val)
			}
		}
		return []string{toks[2].val}, in, len(in) > 0
	}
	if isKeyword(toks, 0, "alter") && isKeyword(toks, 1, "group") && isPredefinedRole(toks[2].val) && isKeyword(toks, 3, "add") {
		return identList(toks, 5), []string{toks[2].val}, true
	}
	return nil, nil, false
}

// anyPredefined reports whether any name is a predefined pg_ role.
func anyPredefined(names []string) bool {
	for _, n := range names {
		if isPredefinedRole(n) {
			return true
		}
	}
	return false
}

// isRoleAttrStatement reports a CREATE/ALTER ROLE|USER|GROUP that can carry role
// attributes: every CREATE, and every ALTER except the SET / RESET / RENAME / IN
// DATABASE / ADD|DROP USER forms (which carry settings or members, never
// attributes).
func isRoleAttrStatement(toks []globalsToken) bool {
	if len(toks) < 4 {
		return false
	}
	if !(isKeyword(toks, 1, "role") || isKeyword(toks, 1, "user") || isKeyword(toks, 1, "group")) {
		return false
	}
	if isKeyword(toks, 0, "create") {
		return true
	}
	if !isKeyword(toks, 0, "alter") {
		return false
	}
	for _, kw := range []string{"set", "reset", "rename", "in", "add", "drop"} {
		if isKeyword(toks, 3, kw) {
			return false
		}
	}
	return true
}

// rewriteRoleAttrs replaces the privileged attribute words that follow the role
// name in one CREATE/ALTER ROLE statement (WITH is optional in PostgreSQL's
// grammar, so it is not relied on) and returns the attributes it removed, in
// upper case. It scans with the same quoting rules as tokenizeStatement so
// nothing inside a literal (a password) or a quoted name can match.
func rewriteRoleAttrs(stmt string) (string, []string) {
	var b strings.Builder
	var removed []string
	words := 0 // words and quoted identifiers seen: CREATE, ROLE, <name>
	i, n := 0, len(stmt)
	for i < n {
		c := stmt[i]
		switch {
		case c == '\'':
			escapes := isEscapeStringStart(stmt, i)
			start := i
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
			if i > n {
				i = n
			}
			b.WriteString(stmt[start:i])
		case c == '"':
			start := i
			i++
			for i < n {
				if stmt[i] == '"' {
					if i+1 < n && stmt[i+1] == '"' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			if i > n {
				i = n
			}
			words++
			b.WriteString(stmt[start:i])
		case c == '-' && i+1 < n && stmt[i+1] == '-':
			start := i
			for i < n && stmt[i] != '\n' {
				i++
			}
			b.WriteString(stmt[start:i])
		case isWordByte(c):
			start := i
			for i < n && (isWordByte(stmt[i]) || stmt[i] == '$') {
				i++
			}
			word := stmt[start:i]
			words++
			if repl, ok := privilegedRoleAttrs[strings.ToLower(word)]; ok && words > 3 {
				b.WriteString(repl)
				removed = append(removed, strings.ToUpper(word))
				continue
			}
			b.WriteString(word)
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), removed
}

// note renders the operator note for a sanitized globals script, or ""
// when nothing was removed.
func (r globalsRemovals) note() string {
	var parts []string
	if len(r.roles) > 0 {
		listed, more := r.roles, ""
		if len(listed) > maxListedRoles {
			more = fmt.Sprintf("; and %d more role(s)", len(listed)-maxListedRoles)
			listed = listed[:maxListedRoles]
		}
		per := make([]string, len(listed))
		for i, role := range listed {
			per[i] = core.QuoteIdent(role) + ": " + strings.Join(r.what[role], ", ")
		}
		parts = append(parts, "Removed cluster-wide powers from migrated roles, so on this server each one stays inside its own databases — "+
			strings.Join(per, "; ")+more+
			". Grant one back yourself only if you really need it (a role with any of these can read or change other apps' data, or take over the server).")
	}
	if len(r.skipped) > 0 {
		parts = append(parts, fmt.Sprintf("Skipped %d kind(s) of statement that a roles-and-tablespaces dump should not contain, so they were not run on this server: %s.",
			len(r.skipped), strings.Join(r.skipped, ", ")))
	}
	return strings.Join(parts, " ")
}
