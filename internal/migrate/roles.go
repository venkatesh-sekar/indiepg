package migrate

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// A whole-server import adds the roles of the source that are new here. It never changes
// a role that was here before: when a name is taken it stops before writing anything, and
// the operator says which of them to use as they are. So there is nothing to put back when
// an import fails. The roles it added stay for the next try, which knows them by their
// object ID and the mark in their comment (see ownRoles).

// roleMarkPrefix opens the comment on a role that an unfinished import added.
const roleMarkPrefix = "indiepg:import v1 "

// roleDef is what a pg_dumpall script says about a role.
type roleDef struct {
	attrs    string // everything after ALTER ROLE name WITH, the password included
	settings []string
	comment  string            // as a literal, empty for none
	in       map[string]string // the roles it is a member of, with the options
}

// roleDefs reads the roles of a pg_dumpall -g script.
func roleDefs(sql string) map[string]*roleDef {
	defs := map[string]*roleDef{}
	get := func(name string) *roleDef {
		if defs[name] == nil {
			defs[name] = &roleDef{in: map[string]string{}}
		}
		return defs[name]
	}
	for _, seg := range splitGlobals(sql) {
		if !seg.stmt {
			continue
		}
		toks := tokenizeStatement(seg.text)
		switch {
		case isKeyword(toks, 0, "alter") && isKeyword(toks, 1, "role") && len(toks) > 3:
			d, rest := get(toks[2].val), afterRoleName(seg.text)
			if isKeyword(toks, 3, "with") {
				d.attrs = rest
			} else {
				d.settings = append(d.settings, rest)
			}
		case isKeyword(toks, 0, "comment") && isKeyword(toks, 2, "role") && len(toks) > 4:
			get(toks[3].val).comment = strings.TrimPrefix(afterRoleName(seg.text), "IS ")
		default:
			granted, grantees, ok := membershipGrant(toks)
			if !ok {
				continue
			}
			for _, g := range granted {
				for _, m := range grantees {
					o := membershipOptions(toks)
					if had, twice := get(m).in[g]; twice {
						o = mergeOptions(had, o)
					}
					get(m).in[g] = o
				}
			}
		}
	}
	return defs
}

// afterRoleName returns what follows the role in ALTER ROLE and COMMENT ON ROLE.
func afterRoleName(stmt string) string {
	_, rest, _ := strings.Cut(strings.TrimSpace(stmt), "ROLE ")
	end := strings.IndexByte(rest, ' ')
	if strings.HasPrefix(rest, `"`) {
		for end = 1; end < len(rest); end++ {
			if rest[end] != '"' {
				continue
			}
			if end+1 < len(rest) && rest[end+1] == '"' {
				end++
				continue
			}
			end++
			break
		}
	}
	return strings.TrimSuffix(strings.TrimSpace(rest[max(end, 0):]), ";")
}

// membershipOptions returns the options of a GRANT role TO role. Who granted it isn't one
// of them: here it is always the superuser.
func membershipOptions(toks []globalsToken) string {
	from := keywordIndex(toks, "with")
	if from < 0 {
		return ""
	}
	to := len(toks)
	if i := keywordIndex(toks[from:], "granted"); i >= 0 { // a role may have that name
		to = from + i
	}
	var words []string
	for _, t := range toks[from+1 : to] {
		if t.val != ";" {
			words = append(words, strings.ToUpper(t.val))
		}
	}
	return strings.Join(words, " ")
}

// mergeOptions returns what a member may do that was given the same role twice. From
// PostgreSQL 16 each role that gives it does so with options of its own, and the member
// has what any of them allows.
func mergeOptions(a, b string) string {
	var o []string
	if strings.Contains(a+b, "ADMIN OPTION") || strings.Contains(a+b, "ADMIN TRUE") {
		o = append(o, "ADMIN OPTION")
	}
	if strings.Contains(a, "INHERIT FALSE") && strings.Contains(b, "INHERIT FALSE") {
		o = append(o, "INHERIT FALSE")
	} else if strings.Contains(a+b, "INHERIT") {
		o = append(o, "INHERIT TRUE")
	}
	if strings.Contains(a, "SET FALSE") && strings.Contains(b, "SET FALSE") {
		o = append(o, "SET FALSE")
	}
	return strings.Join(o, ", ")
}

// sameMembership reports whether a membership here gives no more than on the source.
// Servers before PostgreSQL 16 know only ADMIN.
func sameMembership(here, source string) bool {
	for _, o := range []string{"ADMIN OPTION", "ADMIN TRUE", "INHERIT TRUE", "SET TRUE"} {
		admin := strings.HasPrefix(o, "ADMIN")
		if strings.Contains(here, o) && !strings.Contains(source, o) && (admin || strings.Contains(source, strings.Fields(o)[0])) {
			return false
		}
	}
	return true
}

// roleUse is what a role of this server may do and what it is used for.
type roleUse struct {
	OID       uint32   `json:"oid"`
	Admin     bool     `json:"admin"` // has rights over the whole server, itself or through a role
	Owns      []string `json:"owns"`  // databases
	Databases []string `json:"uses"`  // where it owns something or was granted something
	Comment   string   `json:"comment"`
}

// ServerRoles describes the roles and tablespaces of this server.
type ServerRoles struct {
	Roles       map[string]roleUse `json:"roles"`
	Tablespaces []string           `json:"tablespaces"`
}

const serverRolesSQL = `WITH big AS (SELECT oid FROM pg_roles WHERE rolsuper OR rolcreaterole OR rolreplication OR rolbypassrls
  OR (starts_with(rolname::text, 'pg_') AND rolname <> 'pg_database_owner'))
SELECT json_build_object(
 'tablespaces', (SELECT json_agg(spcname) FROM pg_tablespace),
 'roles', (SELECT json_object_agg(r.rolname, json_build_object(
   'oid', r.oid::bigint,
   'admin', EXISTS (SELECT 1 FROM big WHERE pg_has_role(r.oid, big.oid, 'MEMBER')),
   'comment', shobj_description(r.oid, 'pg_authid'),
   'owns', (SELECT json_agg(datname ORDER BY datname) FROM pg_database WHERE datdba = r.oid),
   'uses', (SELECT json_agg(DISTINCT d.datname) FROM pg_shdepend s JOIN pg_database d
     ON d.oid = CASE WHEN s.classid = 'pg_database'::regclass THEN s.objid ELSE s.dbid END
     WHERE s.refclassid = 'pg_authid'::regclass AND s.refobjid = r.oid))) FROM pg_roles r))`

// ServerRoles implements Engine.
func (e *engine) ServerRoles(ctx context.Context, conn ConnInfo) (ServerRoles, error) {
	var s ServerRoles
	out, err := e.psqlScalar(ctx, conn, "postgres", serverRolesSQL)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		return s, core.InternalError("malformed description of this server's roles").Wrap(err)
	}
	return s, nil
}

// rolePlan says what an import does about the roles of the source.
type rolePlan struct {
	made   []string          // new here, or added by an earlier try of this import
	kept   []string          // were here before and are used as they are
	script string            // adds the new ones, marked as unfinished
	finish string            // gives them the comments they have on the source
	tokens map[string]string // what the made ones are marked with
}

// planRoles compares the filtered script of the source with the roles of this server
// (local is a pg_dumpall -g of it) and refuses names that are taken, unless the operator
// chose to use the role that has it. token marks the new roles, own has the tokens of those
// that a stopped try added (see ownRoles), and dbs are the databases of the import.
func planRoles(token string, own map[string]string, source, local string, server ServerRoles, dbs, use []string) (*rolePlan, []string, error) {
	created, want, have := globalsCreatedRoles(source), roleDefs(source), roleDefs(local)
	for _, r := range created {
		if want[r] == nil {
			want[r] = &roleDef{in: map[string]string{}}
		}
	}
	p := &rolePlan{tokens: map[string]string{}}
	fresh, made := map[string]bool{}, map[string]bool{}
	for _, r := range created {
		if _, taken := server.Roles[r]; !taken {
			fresh[r], made[r] = true, true
			p.tokens[r] = token
		} else if own[r] != "" && unchangedRole(want[r], have[r], server.Roles[r], dbs) &&
			(server.Roles[r].Comment == roleComment(own[r]) || have[r].comment == want[r].ownComment()) {
			made[r], p.tokens[r] = true, own[r]
		}
	}
	// A role that got into or out of a group since then isn't the one the import added.
	for changed := true; changed; {
		changed = false
		for member, d := range have {
			for group, options := range d.in {
				if !made[member] && !made[group] || panelMembership(member, options) {
					continue
				}
				w, known := "", false
				if want[member] != nil {
					w, known = want[member].in[group], hasKey(want[member].in, group)
				}
				if made[member] && made[group] && known && sameMembership(options, w) {
					continue
				}
				for _, r := range []string{member, group} {
					if made[r] && !fresh[r] {
						delete(made, r)
						changed = true
					}
				}
			}
		}
	}

	var taken, admins []string
	for _, r := range created {
		switch {
		case made[r]:
			p.made = append(p.made, r)
		case server.Roles[r].Admin:
			admins = append(admins, core.QuoteIdent(r))
		case slices.Contains(use, r):
			p.kept = append(p.kept, r)
		default:
			taken = append(taken, describeTaken(r, want[r], have[r], server.Roles[r]))
		}
	}
	if len(admins) > 0 {
		return nil, nil, core.ConflictError("the source has roles with the names of administrators of this server, nothing was changed: %s; "+
			"what they own in the imported databases would run with an administrator's rights here", listUpTo(admins, maxListedRoles)).
			WithHint("rename the role here or on the source, then start the import again")
	}
	if len(taken) > 0 {
		return nil, nil, core.ConflictError("%d role(s) of the source already exist on this server, nothing was changed: %s", len(taken), listUpTo(taken, maxListedRoles)).
			WithHint("choose which of them the import may use: they keep the password and the rights they have here, and get what the role of the same name " +
				"owns and may use in the imported databases; or rename a role here or on the source")
	}

	var head, spaces, finish strings.Builder
	var left []string
	head.WriteString(globalsHeader + "BEGIN;\n" + strings.Join(admin.LogGuards(), "\n") + "\n")
	finish.WriteString(globalsHeader + "BEGIN;\n")
	for _, r := range p.made {
		if fresh[r] {
			head.WriteString("CREATE ROLE " + core.QuoteIdent(r) + ";\n")
		}
	}
	for _, r := range p.made {
		id := core.QuoteIdent(r)
		if fresh[r] {
			if want[r].attrs != "" {
				head.WriteString("ALTER ROLE " + id + " " + want[r].attrs + ";\n")
			}
			for _, s := range want[r].settings {
				head.WriteString("ALTER ROLE " + id + " " + s + ";\n")
			}
			head.WriteString("COMMENT ON ROLE " + id + " IS " + core.QuoteLiteral(roleComment(token)) + ";\n")
		}
		finish.WriteString("COMMENT ON ROLE " + id + " IS " + cmp.Or(want[r].ownComment(), "NULL") + ";\n")
	}
	for _, member := range slices.Sorted(maps.Keys(want)) {
		for _, group := range slices.Sorted(maps.Keys(want[member].in)) {
			grant := "GRANT " + core.QuoteIdent(group) + " TO " + core.QuoteIdent(member)
			if o := want[member].in[group]; o != "" {
				grant += " WITH " + o
			}
			if !made[member] || !made[group] {
				if d := have[member]; d != nil {
					if held, is := d.in[group]; is && mergeOptions(held, want[member].in[group]) == mergeOptions(held, held) {
						continue
					}
				}
				left = append(left, grant)
				continue
			}
			head.WriteString(grant + ";\n")
		}
	}
	head.WriteString("COMMIT;\n")
	finish.WriteString("COMMIT;\n")

	// CREATE TABLESPACE can't run in a transaction. One that is here already stays as it is.
	for _, seg := range splitGlobals(source) {
		toks := tokenizeStatement(seg.text)
		i := keywordIndex(toks, "tablespace")
		if !seg.stmt || i < 1 || i+1 >= len(toks) || slices.Contains(server.Tablespaces, toks[i+1].val) ||
			!isKeyword(toks, i-1, "on") && !(i == 1 && (isKeyword(toks, 0, "create") || isKeyword(toks, 0, "alter"))) {
			continue
		}
		if to := keywordIndex(toks, "to"); isKeyword(toks, 0, "grant") && to > i &&
			slices.ContainsFunc(identList(toks, to+1, "with", "granted"), func(r string) bool { return slices.Contains(p.kept, r) }) {
			left = append(left, strings.TrimSuffix(strings.TrimSpace(seg.text), ";"))
			continue
		}
		spaces.WriteString(strings.TrimSpace(seg.text) + "\n")
	}
	p.script, p.finish = head.String()+spaces.String(), finish.String()
	return p, left, nil
}

// ownComment is the comment of a role, without the mark of an unfinished import.
func (d *roleDef) ownComment() string {
	if strings.Contains(d.comment, roleMarkPrefix) {
		return ""
	}
	return d.comment
}

func hasKey(m map[string]string, k string) bool { _, ok := m[k]; return ok }

// unchangedRole reports whether nothing was done with a role since a stopped import added
// it: it has the password and the attributes of the source's, and is used in no database
// but those of the import.
func unchangedRole(want, have *roleDef, use roleUse, dbs []string) bool {
	return have != nil && !use.Admin &&
		sameExpiry(have.attrs) == sameExpiry(want.attrs) && slices.Equal(have.settings, want.settings) &&
		!slices.ContainsFunc(use.Databases, func(d string) bool { return !slices.Contains(dbs, d) })
}

// panelMembership reports whether a membership is the one the panel gives itself in every
// new role. From PostgreSQL 16 on CREATEROLE manages only the roles its holder has the
// ADMIN OPTION on, so HardenPanelRoles grants that, without the rights of the role. Any
// other membership is somebody's change.
func panelMembership(member, options string) bool {
	return member == panelAdminRole && strings.Contains(options, "INHERIT FALSE") && strings.Contains(options, "SET FALSE")
}

var validUntilRE = regexp.MustCompile(` VALID UNTIL '([^']*)'`)

// sameExpiry writes the expiry date in role attributes in UTC: a server prints it in its
// own time zone.
func sameExpiry(attrs string) string {
	return validUntilRE.ReplaceAllStringFunc(attrs, func(m string) string {
		for _, layout := range []string{"2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05.999999-07:00"} {
			if t, err := time.Parse(layout, validUntilRE.FindStringSubmatch(m)[1]); err == nil {
				return " VALID UNTIL '" + t.UTC().Format(time.DateTime) + " UTC'"
			}
		}
		return m
	})
}

var rolePasswordRE = regexp.MustCompile(` PASSWORD '(?:[^']|'')*'`)

// describeTaken says how a role of this server differs from its namesake on the source.
func describeTaken(role string, want, have *roleDef, use roleUse) string {
	if have == nil {
		have = &roleDef{}
	}
	var diffs []string
	hw, ww := rolePasswordRE.FindString(have.attrs), rolePasswordRE.FindString(want.attrs)
	switch {
	case hw == ww:
	case ww == "":
		diffs = append(diffs, "a password here, none known from the source")
	case hw == "":
		diffs = append(diffs, "no password here")
	default:
		diffs = append(diffs, "another password")
	}
	h, w := sameExpiry(strings.Replace(have.attrs, hw, "", 1)), sameExpiry(strings.Replace(want.attrs, ww, "", 1))
	if h != w {
		diffs = append(diffs, "here "+shortAttrs(h)+", on the source "+shortAttrs(w))
	}
	if !slices.Equal(have.settings, want.settings) {
		diffs = append(diffs, "other settings")
	}
	for _, g := range slices.Sorted(maps.Keys(have.in)) {
		if !hasKey(want.in, g) {
			diffs = append(diffs, "here also a member of "+core.QuoteIdent(g))
		}
	}
	if len(diffs) == 0 {
		diffs = append(diffs, "same password and attributes")
	}
	if len(use.Owns) > 0 {
		quoted := make([]string, len(use.Owns))
		for i, d := range use.Owns {
			quoted[i] = core.QuoteIdent(d)
		}
		diffs = append(diffs, "owns here "+listUpTo(quoted, 5))
	}
	return core.QuoteIdent(role) + " (" + strings.Join(diffs, "; ") + ")"
}

// shortAttrs leaves out of a role's attributes what it must not do.
func shortAttrs(attrs string) string {
	var out []string
	for _, w := range strings.Fields(strings.TrimPrefix(attrs, "WITH ")) {
		if w != "INHERIT" && (!strings.HasPrefix(w, "NO") || w == "NOLOGIN" || w == "NOINHERIT") {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}

// listUpTo joins items and says how many it left out.
func listUpTo(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(items[:limit], ", "), len(items)-limit)
}

// prepareRoles filters the dumped globals of the source (see sanitizeGlobals), plans what
// to do about its roles, and writes the script that adds them to path. It changes nothing
// on this server.
func (o *Orchestrator) prepareRoles(ctx context.Context, job Job, path string, dbs []string) (*rolePlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, core.InternalError("cannot read globals dump").Wrap(err)
	}
	filtered, removed := sanitizeGlobals(string(raw))
	here := filepath.Join(o.workDir, "roles-here.sql")
	defer os.Remove(here)
	gd, err := o.engine.DumpGlobals(ctx, job.Target, here)
	if err != nil {
		return nil, withSuffix(err, "; the import has to know the roles of this server, so nothing was changed")
	}
	if gd.NoRolePasswords {
		return nil, core.ExecError("the roles of this server cannot be read, nothing was changed")
	}
	local, err := os.ReadFile(here)
	if err != nil {
		return nil, core.InternalError("cannot read the roles of this server").Wrap(err)
	}
	if o.trusted {
		if err := refuseLesserRoles(string(raw), string(local)); err != nil {
			return nil, err
		}
	}
	server, err := o.engine.ServerRoles(ctx, job.Target)
	if err != nil {
		return nil, err
	}
	own, dbs, err := o.ownRoles(ctx, job.Target, server, dbs)
	if err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	plan, left, err := planRoles(token, own, filtered, string(local), server, dbs, job.ExistingRoles)
	if err != nil {
		return nil, err
	}
	if err := o.writeGlobals(path, plan.script); err != nil {
		return nil, err
	}
	if n := removed.note(); n != "" {
		o.note(n)
	}
	if len(plan.kept) > 0 {
		o.note("These roles were here before and were used as they are, as you chose: " + quoteRoleList(plan.kept) +
			". Their passwords and rights on this server are unchanged, and what the source's role of the same name owns or may use " +
			"in the imported databases is theirs here.")
	}
	if len(left) > 0 {
		o.note("Not given, because the import never changes a role that was here before: " + strings.Join(left, "; ") + ". Run what you need yourself.")
	}
	return plan, nil
}

// refuseLesserRoles refuses a restore with superuser rights when a role every server has is
// a superuser here only, like postgres of a managed server: the restore gives what that role
// owns on the source, functions included, to the one here.
func refuseLesserRoles(source, local string) error {
	want, have := roleDefs(source), roleDefs(local)
	for _, r := range slices.Sorted(maps.Keys(protectedGlobalsRoles)) {
		if want[r] != nil && have[r] != nil && have[r].super() && !want[r].super() {
			return core.ConflictError("%s is a superuser here but not on the source, nothing was changed: what it owns there would run with a superuser's rights here", core.QuoteIdent(r)).
				WithHint("import without \"Trusted source\", or import the databases one at a time")
		}
	}
	return nil
}

// super reports whether the role is a superuser.
func (d *roleDef) super() bool {
	attrs, _, _ := strings.Cut(d.attrs, " PASSWORD ")
	return slices.Contains(strings.Fields(attrs), "SUPERUSER")
}

// writeGlobals writes a script that can hold password hashes. WriteFile keeps the mode of
// an existing file, so it is set explicitly too.
func (o *Orchestrator) writeGlobals(path, script string) error {
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		return core.InternalError("cannot write filtered globals dump").Wrap(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return core.InternalError("cannot restrict filtered globals dump").Wrap(err)
	}
	return nil
}

// finishRoles takes the marks of the import off its roles once everything is in place.
func (o *Orchestrator) finishRoles(ctx context.Context, tgt ConnInfo, plan *rolePlan) {
	if len(plan.made) == 0 {
		return
	}
	path := filepath.Join(o.workDir, "roles-done.sql")
	// From here on their IDs alone say that they are the import's.
	err := o.recordRoles(ctx, tgt, plan, rolesFinished)
	if err == nil {
		err = o.writeGlobals(path, plan.finish)
	}
	if err == nil {
		err = o.engine.RestoreGlobals(ctx, tgt, path)
	}
	if err != nil {
		o.log.Warn("could not take the import marks off the new roles", "error", err)
		o.note("The new roles still have a comment that marks them as part of an unfinished import; it has no effect.")
	}
}

// rolesStay adds to the cause of a failed import which roles it leaves on this server.
func (o *Orchestrator) rolesStay(ctx context.Context, job Job, plan *rolePlan, cause error) error {
	if len(plan.made) == 0 {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
	defer cancel()
	here, err := o.engine.ServerRoles(ctx, job.Target)
	if err != nil {
		return withSuffix(cause, "; the roles of the source may have been added")
	}
	// The mark tells them from a role that somebody else made in the meantime.
	stay := slices.DeleteFunc(slices.Clone(plan.made), func(r string) bool { return here.Roles[r].Comment != roleComment(plan.tokens[r]) })
	if len(stay) == 0 {
		return withSuffix(cause, "; no role was added or changed")
	}
	return withSuffix(cause, "; the import added these roles and they stay for another try: "+quoteRoleList(stay)+
		" (drop them if you do not repeat it); no other role was changed")
}
