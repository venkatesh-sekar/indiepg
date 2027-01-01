package migrate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

const planTOC = `;
; Archive created at 2025-01-01 00:00:00 UTC
;     Format: CUSTOM
;
; Selected TOC Entries:
;
5; 2615 100 SCHEMA - tools app
6; 2615 101 SCHEMA - tools two app
2; 3079 102 EXTENSION - pgcrypto 
3500; 0 0 COMMENT - EXTENSION pgcrypto 
215; 1259 103 TABLE public items app
3501; 0 0 ACL public TABLE items app
2100; 826 104 DEFAULT ACL public DEFAULT PRIVILEGES FOR TABLES app
3300; 0 103 TABLE DATA public items app
3400; 2606 105 CONSTRAINT public items items_pkey app
`

func TestDumpStatements(t *testing.T) {
	got := dumpStatements("-- a comment; ALTER TABLE x OWNER TO y;\n\\restrict abc\nSET a = 'x;\n''y';\n" +
		"CREATE FUNCTION f() AS $body$\nGRANT ALL ON TABLE a TO b;\n$$;\n$body$;\n/* one; /* two; */ */ CREATE TABLE \"a;\"\"b\" (n int);\n" +
		"SELECT E'it\\'s; one';\n\\unrestrict abc\n")
	require.Len(t, got, 4)
	require.Equal(t, "SET a = 'x;\n''y';", got[0])
	require.True(t, strings.HasPrefix(got[1], "CREATE FUNCTION f()") && strings.HasSuffix(got[1], "$body$;"))
	require.Contains(t, got[2], `CREATE TABLE "a;""b" (n int);`)
	require.Equal(t, `SELECT E'it\'s; one';`, got[3])
}

func TestParsePlan(t *testing.T) {
	ddl := `CREATE SCHEMA tools;
CREATE SCHEMA "tools two";
ALTER SCHEMA tools OWNER TO app;
CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA tools;
CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA public;
ALTER SCHEMA public OWNER TO pg_database_owner;
CREATE TABLE public.items (n int);
ALTER TABLE public.items OWNER TO "The App";
ALTER FUNCTION public.f(a integer, b character varying[], "c d" public."T") OWNER TO app;
ALTER OPERATOR public.<-> (integer, integer) OWNER TO app;
ALTER TABLE public."odd -- name /* */" OWNER TO app;
ALTER LARGE OBJECT 4711 OWNER TO app;
ALTER TABLE ONLY public.items ADD CONSTRAINT items_pkey PRIMARY KEY (n);
GRANT SELECT(a),UPDATE(b) ON TABLE public.items TO reader;
GRANT ALL ON FUNCTION public.f(a integer) TO "The App" WITH GRANT OPTION;
REVOKE USAGE ON SCHEMA public FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE app IN SCHEMA public GRANT SELECT ON TABLES TO reader;
`
	p := parsePlan(planTOC, ddl, true)
	require.Empty(t, append(p.blockers, p.unowned...))
	require.Equal(t, []dumpExtension{{name: "pgcrypto", schema: "tools"}, {name: "uuid-ossp", schema: "public"}}, p.extensions)
	require.Equal(t, "pg_database_owner", p.publicOwner)
	require.Contains(t, p.owners, ownerChange{object: `table public.items`, role: "The App"})
	require.Contains(t, p.owners, ownerChange{object: `table public."odd -- name /* */"`, role: "app"})
	require.Len(t, p.owners, 6)
	require.Len(t, p.grants, 3)
	require.Len(t, p.defaultACLs, 1)

	list := strings.Join(p.entries, "\n")
	for _, kept := range []string{"TABLE public items app", "SCHEMA - tools two", "TABLE DATA public items", "CONSTRAINT public items"} {
		require.Contains(t, list, kept)
	}
	for _, left := range []string{"EXTENSION", "ACL", "SCHEMA - tools app"} {
		require.NotContains(t, list, left, "the superuser's part")
	}
	require.False(t, p.bypassRLS)

	// Without owners (one database, everything goes to its owner) only the
	// extensions matter.
	p = parsePlan(planTOC, ddl, false)
	require.Len(t, p.extensions, 2)
	require.Empty(t, append(p.grants, p.defaultACLs...))
	require.Empty(t, p.publicOwner)

	rls := "10; 0 1 ROW SECURITY public items app\n"
	require.False(t, parsePlan(planTOC+rls, "", true).bypassRLS)
	views := rls + "11; 0 1 MATERIALIZED VIEW DATA public my v app one\n12; 0 1 MATERIALIZED VIEW DATA public other app\n"
	for _, kind := range []string{"MATERIALIZED VIEW", "TABLE"} { // since PostgreSQL 16, and before
		p = parsePlan(planTOC+views, `ALTER `+kind+` public."my v" OWNER TO "app one";`+"\n", true)
		require.True(t, p.bypassRLS)
		require.Equal(t, []ownerChange{{object: `materialized view public."my v"`, role: "app one"}}, p.refresh)
	}
}

// Statements that pg_dump does not write in this form are refused, never run.
func TestParsePlan_refusesUnknownForms(t *testing.T) {
	for _, stmt := range []string{
		`CREATE EXTENSION IF NOT EXISTS file_fdw WITH SCHEMA public`,
		`CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA public VERSION '1.0'`,
		`CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA pg_temp`,
		`GRANT app TO reader`,
		`GRANT SELECT ON TABLE pg_catalog.pg_authid TO reader`,
		`GRANT SELECT ON TABLE public.a, public.b TO reader`,
		`GRANT ALL ON DATABASE other TO reader`,
		`GRANT ALL ON PARAMETER work_mem TO reader`,
		`GRANT ALL ON TABLESPACE fast TO reader`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE app GRANT SELECT ON TABLES TO app.x`,
	} {
		p := parsePlan("", stmt+";\n", true)
		require.NotEmpty(t, p.blockers, stmt)
		require.Empty(t, append(p.grants, p.defaultACLs...), stmt)
		require.Empty(t, p.extensions, stmt)
	}
	for _, stmt := range []string{
		`ALTER DATABASE other OWNER TO app`,
		`ALTER EVENT TRIGGER e OWNER TO app`,
		`ALTER TABLE pg_catalog.pg_class OWNER TO app`,
		`ALTER TABLE public.a RENAME TO b OWNER TO app`,
		`ALTER TABLE public.a, public.b OWNER TO app`,
		`ALTER FUNCTION public.f() RESET ALL OWNER TO app`,
	} {
		p := parsePlan("", stmt+";\n", true)
		require.NotEmpty(t, p.unowned, stmt)
		require.Empty(t, p.owners, stmt)
	}
}

func planRunner(ddl string) *exec.FakeRunner {
	r := exec.NewFakeRunner()
	r.Default = exec.FakeResponse{Stdout: `{"public":"postgres","publicid":"10","exists":true,"comment":"` + tempMark + `10","code":false,"privileged":[],"dbs":[],"roles":[]}`}
	r.On("to_json(pg_get_userbyid(datdba))", exec.FakeResponse{Stdout: `"myapp"`})
	r.On("json_agg(rolname) FROM pg_roles r", exec.FakeResponse{Stdout: `["postgres"]`})
	r.On("pg_restore -l", exec.FakeResponse{Stdout: planTOC})
	r.On("-f - ", exec.FakeResponse{Stdout: ddl})
	return r
}

// The dump's own statements only ever run in a pg_restore that is logged in as the
// temporary role, whose password appears in no argument and no file afterwards.
func TestRestore_logsInAsTemporaryRole(t *testing.T) {
	r := planRunner("CREATE EXTENSION IF NOT EXISTS citext WITH SCHEMA public;\n")
	dir := t.TempDir()
	var restore exec.RunSpec
	var passfile string
	w := writingRunner{FakeRunner: r, onRun: func(spec exec.RunSpec) {
		if spec.Name == "pg_restore" && spec.Args[0] == "-d" {
			restore = spec
			files, err := filepath.Glob(filepath.Join(dir, "*.pass"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			b, err := os.ReadFile(files[0])
			require.NoError(t, err)
			info, err := os.Stat(files[0])
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			passfile = string(b)
		}
	}}
	e := NewEngine(w, nil).(*engine)
	require.NoError(t, e.Restore(context.Background(), localConn(), filepath.Join(dir, "x.dump"), "appdb", RestoreOpts{NoOwner: true, Jobs: 3}))

	conn := restore.Args[1]
	require.Regexp(t, `host='?127\.0\.0\.1'? .*user=indiepg_restore_[0-9a-f]{16} dbname='?appdb'? passfile=`, conn)
	args := strings.Join(restore.Args, " ")
	for _, want := range []string{"--no-owner", "--no-acl", "-L ", "-j 3"} {
		require.Contains(t, args, want)
	}
	password := strings.TrimSpace(passfile[strings.LastIndex(passfile, ":")+1:])
	require.Len(t, password, 48)
	var scripts string
	for _, c := range r.Calls() {
		require.NotContains(t, strings.Join(append(c.Args, c.Env...), " ")+c.Stdin, password, "password outside its file")
		if c.Name == "psql" && c.Stdin != "" {
			require.True(t, strings.HasPrefix(c.Stdin, "SET TRANSACTION READ WRITE;\n"+strings.Join(scriptHeader, ";\n")+";\n") ||
				strings.HasPrefix(c.Stdin, strings.Join(scriptHeader, ";\n")+";\n"), c.Stdin)
			scripts += c.Stdin
		}
	}
	require.Contains(t, scripts, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT CONNECTION LIMIT 5 ")
	require.NotContains(t, scripts, "BYPASSRLS")
	require.Contains(t, scripts, `CREATE EXTENSION IF NOT EXISTS "citext" WITH SCHEMA "public"`)
	require.Contains(t, scripts, "DROP ROLE IF EXISTS indiepg_restore_")
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestRestore_failureRemovesTemporaryRole(t *testing.T) {
	r := planRunner("")
	r.On("user=indiepg_restore_", exec.FakeResponse{Stderr: "pg_restore: error: could not execute query: ERROR:  boom\nCommand was: secret", ExitCode: 1, Err: context.Canceled})
	e := NewEngine(r, nil)
	err := e.Restore(context.Background(), localConn(), filepath.Join(t.TempDir(), "x.dump"), "appdb", RestoreOpts{NoOwner: true})
	require.Error(t, err)
	require.Contains(t, errorStderr(err), "boom")
	require.NotContains(t, errorStderr(err), "secret")
	calls := r.Calls()
	require.Contains(t, calls[len(calls)-1].Stdin, "DROP ROLE IF EXISTS indiepg_restore_")
}

func TestCheckRestore_listsWhatNeedsSuperuser(t *testing.T) {
	stderr := `pg_restore: connecting to database for restore
pg_restore: creating FUNCTION "public.fast(integer)"
pg_restore: while PROCESSING TOC:
pg_restore: from TOC entry 216; 1255 16390 FUNCTION fast(integer) app
pg_restore: error: could not execute query: ERROR:  permission denied for language c
Command was: CREATE FUNCTION secret
pg_restore: from TOC entry 217; 1259 16391 TABLE places app
pg_restore: error: could not execute query: ERROR:  type "geo" does not exist
Command was: CREATE TABLE secret
`
	check := func(ddl string) string {
		r := planRunner(ddl)
		r.On("user=indiepg_restore_", exec.FakeResponse{Stderr: stderr, ExitCode: 1, Err: context.Canceled})
		err := NewEngine(r, nil).CheckRestore(context.Background(), localConn(), filepath.Join(t.TempDir(), "x.dump"), RestoreOpts{NoOwner: true})
		var ce *core.Error
		require.ErrorAs(t, err, &ce)
		require.Contains(t, ce.Hint, "trusted source")
		require.NotContains(t, err.Error(), "secret")
		for _, c := range r.Calls() {
			if c.Name == "psql" && strings.Contains(strings.Join(c.Args, " "), "appdb") {
				t.Errorf("the check touched the target database: %v", c.Args)
			}
		}
		return err.Error()
	}
	got := check("")
	require.Contains(t, got, "FUNCTION fast(integer): permission denied for language c")
	require.Contains(t, got, `TABLE places: type "geo" does not exist`)

	got = check("CREATE EXTENSION IF NOT EXISTS postgis WITH SCHEMA public;\n")
	require.Contains(t, got, `extension "postgis"`)
	require.Contains(t, got, "FUNCTION fast(integer)")
	require.NotContains(t, got, "places", "only fails because the extension is missing")
}

func TestCheckRestore_refusedLogin(t *testing.T) {
	r := planRunner("")
	r.On("user=indiepg_restore_", exec.FakeResponse{Stderr: `pg_restore: error: connection to server at "127.0.0.1", port 5432 failed: FATAL:  no pg_hba.conf entry`, ExitCode: 1, Err: context.Canceled})
	err := NewEngine(r, nil).CheckRestore(context.Background(), localConn(), filepath.Join(t.TempDir(), "x.dump"), RestoreOpts{NoOwner: true})
	var ce *core.Error
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Hint, "pg_hba.conf")
}

// deadlineRunner notes how long each command of the cleanup may still take.
type deadlineRunner struct {
	*exec.FakeRunner
	drop, role time.Time
}

func (d *deadlineRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	switch until, _ := ctx.Deadline(); {
	case strings.Contains(strings.Join(spec.Args, " "), "DROP DATABASE"):
		d.drop = until
		time.Sleep(time.Millisecond)
	case strings.Contains(spec.Stdin, " NOLOGIN"):
		d.role = until
	}
	return d.FakeRunner.Run(ctx, spec)
}

// DROP DATABASE can wait for minutes, for example for a running archive_command.
// The temporary login must be closed even when that uses up the time of the drop.
func TestCheckRestore_slowDropStillClosesTheLogin(t *testing.T) {
	r := &deadlineRunner{FakeRunner: planRunner("")}
	require.NoError(t, NewEngine(r, nil).CheckRestore(context.Background(), localConn(), filepath.Join(t.TempDir(), "x.dump"), RestoreOpts{NoOwner: true}))
	require.False(t, r.drop.IsZero(), "the scratch database is dropped")
	require.True(t, r.role.After(r.drop), "the role is removed within a time limit of its own")
}

func TestCheckRestore_trustedRunsNothing(t *testing.T) {
	r := exec.NewFakeRunner()
	require.NoError(t, NewEngine(r, nil).CheckRestore(context.Background(), localConn(), "x.dump", RestoreOpts{Trusted: true}))
	require.Zero(t, r.CallCount())
}

func TestCleanupRestores(t *testing.T) {
	const live, dead = "indiepg_restore_00000000000000aa", "indiepg_restore_00000000000000bb"
	liveRestores.Store(live, true)
	defer liveRestores.Delete(live)
	r := exec.NewFakeRunner()
	r.Default = exec.FakeResponse{Stdout: `{"exists":true,"comment":"` + tempMark + `16385","dbs":["appdb"]}`}
	r.On("starts_with", exec.FakeResponse{Stdout: `{"dbs":["indiepg_check_00000000000000cc","indiepg_check_mine"],"roles":["` + live + `","` + dead + `","indiepg_restore_mine"]}`})
	require.NoError(t, NewEngine(r, nil).CleanupRestores(context.Background(), localConn()))
	var all string
	for _, c := range r.Calls() {
		all += strings.Join(c.Args, " ") + c.Stdin
	}
	require.Contains(t, all, "DROP ROLE IF EXISTS "+dead)
	require.Contains(t, all, "FROM pg_roles WHERE oid = 16385 ", "the role noted by its object id gets the schema public back")
	require.Contains(t, all, "indiepg_check_00000000000000cc")
	require.NotContains(t, all, live, "in use by an import that is still running")
	require.NotContains(t, all, "indiepg_restore_mine")
	require.NotContains(t, all, "indiepg_check_mine")
}

// The note names the owner of public by object id: a name could belong to
// another role by the time a cleanup reads it. Anything else gives it to nobody.
func TestTempLogin_notesOwnerOfPublic(t *testing.T) {
	r := planRunner("")
	require.NoError(t, NewEngine(r, nil).Restore(context.Background(), localConn(), filepath.Join(t.TempDir(), "x.dump"), "appdb", RestoreOpts{}))
	var all string
	for _, c := range r.Calls() {
		all += strings.Join(c.Args, " ") + c.Stdin
	}
	require.Contains(t, all, " IS '"+tempMark+"10'")
	for _, note := range []string{"", "myapp", "16385; DROP ROLE x", "-1", "99999999999"} {
		r := exec.NewFakeRunner()
		r.Default = exec.FakeResponse{Stdout: `{"exists":true,"comment":"` + tempMark + note + `","dbs":["appdb"]}`}
		require.NoError(t, NewEngine(r, nil).(*engine).dropRestoreRole(context.Background(), localConn(), "indiepg_restore_00000000000000bb"))
		var all string
		for _, c := range r.Calls() {
			all += c.Stdin
		}
		require.Contains(t, all, "FROM pg_roles WHERE oid = 0 ", note)
		require.NotContains(t, all, "DROP ROLE x", note)
	}
}

// A name alone does not make a role ours: without the note an import writes on
// it, it is left alone.
func TestDropRestoreRole_onlyItsOwn(t *testing.T) {
	const role = "indiepg_restore_00000000000000bb"
	for _, comment := range []string{`null`, `""`, `"my own login"`} {
		r := exec.NewFakeRunner()
		r.Default = exec.FakeResponse{Stdout: `{"exists":true,"comment":` + comment + `,"dbs":["appdb"]}`}
		err := NewEngine(r, nil).(*engine).dropRestoreRole(context.Background(), localConn(), role)
		require.ErrorContains(t, err, "left alone")
		require.Equal(t, 1, r.CallCount(), "only the question what the role is")
	}
}

// An import whose result could not be counted stops before the dump, whatever the
// source is trusted with.
func TestDirect_uncountableTargetChangesNothing(t *testing.T) {
	refusal := core.ExecError("could not log in")
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	for _, trusted := range []bool{false, true} {
		eng := &fakeEngine{existing: map[string]bool{"appdb": true}, dumpInfo: DumpInfo{SizeBytes: 1}, targetErr: refusal}
		o := newOrch(t, eng, nil, nil)
		o.SetTrustedSource(trusted)
		require.ErrorIs(t, o.Direct(context.Background(), job, &fakeRecorder{}), refusal)
		require.Empty(t, append(append(append(eng.created, eng.dropped...), eng.restores...), eng.checks...))
		require.Empty(t, eng.renames)
	}
}

func TestDirect_checksBeforeAnyChange(t *testing.T) {
	refusal := core.ValidationError("cannot be imported")
	single := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb", Overwrite: true}
	eng := &fakeEngine{existing: map[string]bool{"appdb": true}, dumpInfo: DumpInfo{SizeBytes: 1}, checkErr: refusal}
	require.ErrorIs(t, newOrch(t, eng, nil, nil).Direct(context.Background(), single, &fakeRecorder{}), refusal)
	require.Equal(t, []string{"dump"}, eng.checks)
	require.Empty(t, eng.renames)
	require.Empty(t, append(append(eng.created, eng.dropped...), eng.restores...))
	require.Equal(t, 1, eng.cleanups)

	cluster := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}
	eng = &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}, {Name: "other"}}, checkErr: refusal}
	err := newOrch(t, eng, nil, nil).Direct(context.Background(), cluster, &fakeRecorder{})
	require.ErrorContains(t, err, `database "appdb"`)
	require.Zero(t, eng.globalsRestore)
	require.Empty(t, append(eng.dropped, eng.restores...))
}

func TestDirect_trustedSource(t *testing.T) {
	job := Job{Mode: ModeSingleDB, Source: srcConn("appdb"), Target: tgtConn(), TargetDatabase: "appdb"}
	for _, trusted := range []bool{false, true} {
		eng := &fakeEngine{dumpInfo: DumpInfo{SizeBytes: 1}}
		o, rec := newOrch(t, eng, nil, nil), &notesRecorder{}
		if trusted { // never the default
			o.SetTrustedSource(true)
		}
		require.NoError(t, o.Direct(context.Background(), job, rec))
		require.Equal(t, trusted, eng.restoreOpts[0].Trusted)
		require.Equal(t, trusted, strings.Contains(strings.Join(rec.notes, "\n"), "superuser rights"))
	}
}

// The panel shows the reasons of a refusal as a list: every one must be a line
// of its own behind the message, whatever the source named its objects.
func TestBlockedError_oneLinePerReason(t *testing.T) {
	err := blockedError([]string{`event trigger "audit"`, "table \"a\n- b\": reason"}, "; nothing was changed")
	require.Equal(t, "validation: this database cannot be imported as it is without superuser rights; nothing was changed"+
		"\n- event trigger \"audit\"\n- table \"a - b\": reason", err.Error())

	many := make([]string, maxListedBlockers+3)
	for i := range many {
		many[i] = fmt.Sprintf("reason %d", i)
	}
	got := strings.Split(blockedError(many, "").Error(), reasonPrefix)
	require.Len(t, got, 1+maxListedBlockers+1)
	require.Equal(t, "and 3 more", got[len(got)-1])
}

// The server's rights have nothing to do with it, so the message must not send anybody there.
func TestNewerMinorVersionOnTheSource(t *testing.T) {
	reason := `TABLE public.a: unrecognized parameter "pg_attver"`
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{Stderr: "pg_restore: error: could not execute query: ERROR:  " + reason, ExitCode: 1, Err: core.ExecError("exit status 1")})
	for name, err := range map[string]error{
		"default": blockedError([]string{reason, reason}, "; nothing was changed"),
		"trusted": e.Restore(context.Background(), localConn(), "/work/db.dump", "app", RestoreOpts{Trusted: true}),
	} {
		var ce *core.Error
		require.ErrorAs(t, err, &ce, name)
		require.Contains(t, ce.Error(), "the source runs a newer minor version of PostgreSQL than this server", name)
		require.NotContains(t, ce.Error()+ce.Hint, "superuser", name)
		require.Contains(t, ce.Hint, "install the PostgreSQL updates on this server", name)
	}
	require.ErrorContains(t, blockedError([]string{`TABLE public.a: unrecognized parameter "lists"`}, ""), "without superuser rights")
}

func TestWithSuffix_staysInFrontOfTheReasons(t *testing.T) {
	refused := blockedError([]string{"one", "two"}, "")
	got := withSuffix(withSuffix(refused, `; database "app"`), "; the dump is kept in S3 for retry")
	require.Equal(t, "validation: this database cannot be imported as it is without superuser rights"+
		"; database \"app\"; the dump is kept in S3 for retry\n- one\n- two", got.Error())
	require.NotContains(t, refused.Error(), "app", "the original error is not changed")

	require.Equal(t, "validation: plain; more", withSuffix(core.ValidationError("plain"), "; more").Error())
}

// Names are compared and quoted as UTF-8. A dump that writes them in another
// encoding is only read when they're the same bytes in both.
func TestParsePlan_namesInAnotherEncoding(t *testing.T) {
	for _, tc := range []struct {
		encoding, name string
		refused        bool
	}{
		{"UTF8", "caf\u00e9", false},
		{"LATIN1", "cafe", false},
		{"LATIN1", "caf\xe9", true},
		{"SQL_ASCII", "caf\u00e9", false},
		{"SQL_ASCII", "caf\xe9", true},
	} {
		p := parsePlan("215; 1259 103 TABLE public "+tc.name+" app\n",
			"SET client_encoding = '"+tc.encoding+"';\nALTER TABLE public.\""+tc.name+"\" OWNER TO app;\n", true)
		require.Equal(t, tc.refused, strings.Contains(strings.Join(p.blockers, "\n"), "encoding"), "%s %q: %v", tc.encoding, tc.name, p.blockers)
	}
}
