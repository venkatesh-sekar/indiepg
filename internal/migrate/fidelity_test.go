package migrate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeOptions(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"", "", ""},
		{"ADMIN OPTION", "", "ADMIN OPTION"},
		{"ADMIN TRUE, INHERIT FALSE, SET FALSE", "INHERIT FALSE, SET FALSE", "ADMIN OPTION, INHERIT FALSE, SET FALSE"},
		{"INHERIT TRUE, SET FALSE", "INHERIT FALSE, SET TRUE", "INHERIT TRUE"},
		{"INHERIT FALSE, SET FALSE", "", "INHERIT TRUE"},
	} {
		require.Equal(t, tc.want, mergeOptions(tc.a, tc.b), "%q and %q", tc.a, tc.b)
	}
}

func TestParsePlanKeepsCommentsOnExtensions(t *testing.T) {
	p := parsePlan("", "COMMENT ON EXTENSION \"uuid-ossp\" IS 'it''s\nours; really';\nCOMMENT ON EXTENSION citext IS 'x';\n", false)
	require.Equal(t, map[string]string{"uuid-ossp": "it's\nours; really", "citext": "x"}, p.comments)
}

func TestNoteViews(t *testing.T) {
	eng := &fakeEngine{viewsHere: map[string]MatView{"public.same": {Rows: 1, Hash: "a"}, "public.fewer": {Rows: 1, Hash: "b"}, "public.hard": {Rows: 4}}}
	from := &sourceFacts{views: map[string]MatView{"public.same": {Rows: 1, Hash: "a"}, "public.fewer": {Rows: 20, Hash: "c"}, "public.hard": {Rows: 4}, "public.gone": {Rows: 7, Hash: "d"}}}
	o := newOrch(t, eng, nil, nil)
	o.noteViews(context.Background(), tgtConn(), "app", from)
	require.Len(t, o.Notes(), 2)
	require.Contains(t, o.Notes()[0], "public.fewer (20 rows on the source, 1 here)")
	require.Contains(t, o.Notes()[0], "public.gone (7 rows on the source, not filled here)")
	require.NotContains(t, o.Notes()[0], "public.same")
	require.Contains(t, o.Notes()[1], "public.hard")

	// A dump that was uploaded has no source to ask, so every view is named.
	o = newOrch(t, eng, nil, nil)
	o.noteViews(context.Background(), tgtConn(), "app", nil)
	require.Len(t, o.Notes(), 1)
	for name := range eng.viewsHere {
		require.Contains(t, o.Notes()[0], name)
	}
}

type factsEngine struct {
	*fakeEngine
	facts map[string]*databaseFacts
}

func (f factsEngine) DatabaseFacts(_ context.Context, _ ConnInfo, database string) (*databaseFacts, error) {
	return f.facts[database], nil
}

func TestNoteOutsideNamesWhatStaysBehind(t *testing.T) {
	facts := func(change func(*databaseFacts)) *databaseFacts {
		f := &databaseFacts{Encoding: "UTF8", Owner: "app"}
		f.DB.Collate, f.DB.Ctype, f.DB.Limit = "C.UTF-8", "C.UTF-8", -1
		change(f)
		return f
	}
	src := facts(func(f *databaseFacts) {
		f.DB.Limit, f.Comment, f.Granted, f.DB.Collate, f.DB.Ctype = 7, "shop", []string{"reader", "app"}, "de_DE.utf8", "de_DE.utf8"
		f.Settings = []databaseSettings{{Config: []string{"work_mem=8MB", "timezone=UTC"}}, {Role: "reader", Config: []string{"timezone=UTC"}}}
	})
	here := facts(func(f *databaseFacts) { f.Settings = []databaseSettings{{Config: []string{"timezone=UTC"}}} })
	note := func(src *databaseFacts) []string {
		o := newOrch(t, factsEngine{&fakeEngine{}, map[string]*databaseFacts{"app": here}}, nil, nil)
		o.noteOutside(context.Background(), tgtConn(), "app", &sourceFacts{facts: src})
		return o.Notes()
	}
	got := note(src)
	require.Len(t, got, 3)
	require.Contains(t, got[0], "collation de_DE.utf8")
	require.Contains(t, got[1], `its settings (work_mem, timezone of the role "reader"), its connection limit (7), its comment.`)
	require.NotContains(t, got[1], "8MB", "a setting can hold a secret")
	require.Contains(t, got[2], `none in "app": "reader".`)
	require.Empty(t, note(here))
}

func TestNoteFormerOwners(t *testing.T) {
	eng := factsEngine{&fakeEngine{}, map[string]*databaseFacts{"old": {Owner: "app", Owners: []string{"migrator"}}, "plain": {Owner: "app"}}}
	o := newOrch(t, eng, nil, nil)
	o.noteFormerOwners(context.Background(), tgtConn(), &targetSwap{name: "app", backup: "plain"})
	require.Empty(t, o.Notes())
	o.noteFormerOwners(context.Background(), tgtConn(), &targetSwap{name: "app", backup: "old"})
	require.Len(t, o.Notes(), 1)
	require.Contains(t, o.Notes()[0], `not change or drop them: "migrator".`)
}
