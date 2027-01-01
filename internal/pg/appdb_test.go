package pg

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

var myapp = dbmodel.AppSpec{Database: "myapp", Owner: "myapp_owner", App: "myapp_app", Readonly: "myapp_readonly"}

func TestAppState(t *testing.T) {
	marked := func(state string) map[string]roleFacts {
		return map[string]roleFacts{
			"myapp_owner":    {Comment: admin.AppMarker("myapp", state)},
			"myapp_app":      {Comment: admin.LoginMarker("myapp", admin.LoginApp), Bound: []string{"myapp"}},
			"myapp_readonly": {Comment: admin.LoginMarker("myapp", admin.LoginReadonly), Bound: []string{"myapp"}},
		}
	}
	db := func() *databaseFacts { return &databaseFacts{Owner: "myapp_owner", Limit: -1} }
	for _, c := range []struct {
		name    string
		facts   appFacts
		change  func(f *appFacts)
		state   dbmodel.State
		foreign []string
		gone    []string
	}{
		{name: "nothing", state: dbmodel.StateAbsent},
		{name: "ready", facts: appFacts{Database: db(), Roles: marked(admin.AppReady)}, state: dbmodel.StateReady},
		{name: "creating", facts: appFacts{Database: db(), Roles: marked(admin.AppCreating)}, state: dbmodel.StatePartial},
		{name: "only the owner role", facts: appFacts{Roles: marked(admin.AppCreating)}, state: dbmodel.StatePartial,
			change: func(f *appFacts) { delete(f.Roles, "myapp_app"); delete(f.Roles, "myapp_readonly") }},
		{name: "ready, database gone", facts: appFacts{Roles: marked(admin.AppReady)}, state: dbmodel.StateReady, gone: []string{"database myapp"}},
		{name: "creating, database gone", facts: appFacts{Roles: marked(admin.AppCreating)}, state: dbmodel.StatePartial, gone: []string{"database myapp"}},
		{name: "ready, login gone", facts: appFacts{Database: db(), Roles: marked(admin.AppReady)}, state: dbmodel.StateReady,
			change: func(f *appFacts) { delete(f.Roles, "myapp_app") }, gone: []string{"role myapp_app"}},
		{name: "login of the other kind", facts: appFacts{Database: db(), Roles: marked(admin.AppReady)}, state: dbmodel.StateForeign,
			change: func(f *appFacts) { f.Roles["myapp_readonly"] = f.Roles["myapp_app"] }, foreign: []string{"role myapp_readonly"}},
		{name: "login of a deleted database with this name", facts: appFacts{Database: db(), Roles: marked(admin.AppReady)}, state: dbmodel.StateForeign,
			change: func(f *appFacts) {
				f.Roles["myapp_readonly"] = roleFacts{Comment: admin.LoginMarker("myapp", admin.LoginReadonly)}
			}, foreign: []string{"role myapp_readonly"}},
		{name: "logins without the owner role", facts: appFacts{Roles: marked(admin.AppReady)}, state: dbmodel.StateForeign,
			change: func(f *appFacts) { delete(f.Roles, "myapp_owner") }, foreign: []string{"role myapp_app", "role myapp_readonly"}},
		{name: "database of another owner", facts: appFacts{Database: &databaseFacts{Owner: "someone"}, Roles: marked(admin.AppReady)},
			state: dbmodel.StateForeign, foreign: []string{"database myapp"}},
		{name: "broken database", facts: appFacts{Database: &databaseFacts{Owner: "myapp_owner", Limit: invalidDatabase}, Roles: marked(admin.AppReady)},
			state: dbmodel.StateForeign, foreign: []string{"database myapp"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.change != nil {
				c.change(&c.facts)
			}
			state, foreign := c.facts.judge(myapp)
			require.Equal(t, c.state, state)
			require.Equal(t, c.foreign, foreign)
			if state != dbmodel.StateForeign {
				require.Equal(t, c.gone, c.facts.gone(myapp, state))
			}
		})
	}
}

// loginFake answers the role lookup with one role and commits transactions.
func loginFake(t *testing.T, role string, facts roleFacts) *exec.FakeRunner {
	t.Helper()
	out, err := json.Marshal(map[string]roleFacts{role: facts})
	require.NoError(t, err)
	r := exec.NewFakeRunner()
	r.Default = exec.FakeResponse{Stdout: string(out) + "\n" + committed + "\n"}
	r.On("SELECT", exec.FakeResponse{Stdout: string(out)})
	r.On("pg_stat_activity", exec.FakeResponse{Stdout: "0"})
	return r
}

func TestSetLoginPassword_SendsOnlyTheVerifier(t *testing.T) {
	const secret = "hush-this-password"
	r := loginFake(t, "myapp_app", roleFacts{Login: true, Password: "md5abc"})
	changed, err := newManager(r).SetLoginPassword(context.Background(), "myapp_app", secret)
	require.NoError(t, err)
	require.True(t, changed)
	calls := r.Calls()
	last := calls[len(calls)-1]
	require.True(t, last.Sensitive)
	require.Contains(t, last.Stdin, "SCRAM-SHA-256$")
	require.Less(t, strings.Index(last.Stdin, "log_min_error_statement"), strings.Index(last.Stdin, "SCRAM-SHA-256$"))
	require.NotContains(t, strings.Join(last.Args, " "), "SCRAM-SHA-256$")
	for _, c := range calls {
		require.NotContains(t, fmt.Sprintf("%+v", c), secret)
	}
}

func TestSetLoginPassword_KeepsAMatchingOne(t *testing.T) {
	verifier, err := core.ScramVerifier("the-same-password")
	require.NoError(t, err)
	r := loginFake(t, "myapp_app", roleFacts{Login: true, Password: verifier})
	changed, err := newManager(r).SetLoginPassword(context.Background(), "myapp_app", "the-same-password")
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, r.Calls(), 2, "two questions, no change")
}

func TestRunPsqlTx_NoticesATruncatedScript(t *testing.T) {
	r := exec.NewFakeRunner()
	_, err := newManager(r).runPsqlTx(context.Background(), "myapp", []string{"SELECT 1;"})
	require.ErrorContains(t, err, "ended early")
	r.Default = exec.FakeResponse{Stdout: committed + "\n"}
	_, err = newManager(r).runPsqlTx(context.Background(), "myapp", []string{"SELECT 1;"})
	require.NoError(t, err)
	require.Equal(t, pinEncoding+";\nBEGIN;\nSET TRANSACTION READ WRITE;\nSET LOCAL search_path = pg_catalog;\nSELECT 1;\nCOMMIT;\n\\echo "+committed+"\n", r.Calls()[1].Stdin)
}

func TestSuperuserSQLPinsTheSearchPath(t *testing.T) {
	r := exec.NewFakeRunner()
	r.Default = exec.FakeResponse{Stdout: "{}"}
	m, ctx := newManager(r), context.Background()
	_, _ = m.runPsqlStmtsTx(ctx, "myapp", []string{"SELECT 1;"})
	_, _ = m.runPsql(ctx, "myapp", "SELECT 1")
	var v struct{}
	_ = m.queryJSON(ctx, "myapp", "SELECT 1", &v)
	require.Len(t, r.Calls(), 3)
	for _, c := range r.Calls() {
		sql := strings.Join(c.Args, " ") + c.Stdin
		pin := strings.Index(sql, "search_path = pg_catalog")
		require.GreaterOrEqual(t, pin, 0, sql)
		require.Less(t, pin, strings.Index(sql, "SELECT 1"))
		require.Contains(t, sql[:pin], "client_encoding", "names are read as they are stored")
	}
}

func TestSystemDatabasesAreRefusedWithoutAsking(t *testing.T) {
	for _, db := range []string{"postgres", "template1", "indiepg_check_0123456789abcdef"} {
		r := exec.NewFakeRunner()
		_, err := newManager(r).AddExtension(context.Background(), db, "citext")
		require.Equal(t, core.CodeSafety, core.CodeOf(err))
		require.Empty(t, r.Calls())
	}
}

func TestRedactPasswordLiteral_CutOff(t *testing.T) {
	require.NotContains(t, redactPasswordLiteral(`ERROR at: CREATE ROLE x LOGIN PASSWORD 'half-a-secr`), "half")
}

func TestSessionNameMarksTheScript(t *testing.T) {
	r := exec.NewFakeRunner()
	m := New(Options{Runner: r})
	name := runSessionName(strings.Repeat("x", 63))
	require.LessOrEqual(t, len(name), 63, "PostgreSQL cuts longer names off")
	require.NotEqual(t, name, runSessionName(strings.Repeat("x", 62)))

	_, _ = m.runPsqlTx(context.Background(), "myapp", []string{"SELECT 1;"})
	_, _ = m.runPsqlTx(withSessionName(context.Background(), name), "myapp", []string{"SELECT 1;"})
	calls := r.Calls()
	require.Len(t, calls, 2)
	require.NotContains(t, calls[0].Stdin, "application_name")
	require.Equal(t, strings.Replace(calls[0].Stdin, "BEGIN;", "SET application_name = '"+name+"';\nBEGIN;", 1), calls[1].Stdin)

	dsn, err := buildDSN(connConfig{SocketDir: "/s", User: "u", Database: "d", SessionName: name})
	require.NoError(t, err)
	require.Contains(t, dsn, "application_name="+name)
}
