package migrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNoteDifferences_namesOnlyWhatThereIs(t *testing.T) {
	none := &Details{}
	full := &Details{Extensions: []string{"hstore", "vector"}, AppExtensions: []string{"hstore"}, PassedOn: []string{"people"},
		Multiranges: []string{"spans"}, Defaults: []string{"sales"}, ForeignParts: []string{"orders_eu"}}
	const (
		ext      = `superuser can update or drop them: `
		passed   = `had passed on rights on these objects: people in "shop"`
		multi    = `belong to postgres: spans in "shop"`
		defaults = `did not carry over: sales in "shop"`
		foreign  = `neither imported nor counted: orders_eu in "shop"`
	)
	for _, c := range []struct {
		name                string
		src, original, here *Details
		roles, trusted      bool
		want                []string
	}{
		{"nothing special", none, none, none, false, false, nil},
		{"a dump names every extension", nil, nil, &Details{Extensions: full.Extensions}, false, false, []string{ext + `hstore, vector in "shop"`}},
		{"a source only those of an app", full, nil, none, false, false, []string{ext + `hstore in "shop"`}},
		{"whole server", full, nil, full, true, false, []string{ext, passed, multi, foreign}},
		{"whole server, trusted", full, nil, full, true, true, []string{ext, multi, foreign}},
		{"closed on the source", &Details{Closed: []string{"language sql", "type point"}}, nil, &Details{Closed: []string{"type point"}}, true, true,
			[]string{`could not do so there: language sql in "shop"`}},
		{"not readable", &Details{unread: true}, nil, none, true, false, []string{`isn't named here: "shop"`}},
		{"replaced", none, full, none, false, false, []string{passed, defaults}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := &Orchestrator{}
			var d differences
			d.add("shop", c.src, c.original, c.here, c.roles, c.trusted)
			o.noteDifferences(&d)
			require.Len(t, o.Notes(), len(c.want), "%v", o.Notes())
			for i, w := range c.want {
				require.Contains(t, o.Notes()[i], w)
			}
			o.noteDifferences(&d)
			require.Len(t, o.Notes(), len(c.want), "each is said once")
		})
	}
}

func TestNoteDifferences_everyDatabaseInOneNote(t *testing.T) {
	o := &Orchestrator{}
	var d differences
	for _, db := range []string{"shop", "blog"} {
		d.add(db, nil, nil, &Details{Extensions: []string{"hstore"}}, true, false)
	}
	o.noteDifferences(&d)
	require.Len(t, o.Notes(), 1)
	require.Contains(t, o.Notes()[0], `hstore in "shop"; hstore in "blog".`)
}

// A whole-server import that stops halfway leaves the databases it finished, and with
// them what the person has to know. What can't be read doesn't stop an import.
func TestWholeServerNotesDifferences(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*fakeEngine)
		fails   bool
		want    string
	}{
		"template1": {func(f *fakeEngine) { f.inTemplate1 = []string{"extension hstore"} }, false, "what template1 holds there: extension hstore"},
		"extension": {func(f *fakeEngine) { f.details = &Details{AppExtensions: []string{"hstore"}} }, false, `hstore in "app1"; hstore in "app2"`},
		"stops halfway": {func(f *fakeEngine) {
			f.details = &Details{AppExtensions: []string{"hstore"}}
			f.rowCounts["tgt:app2"] = map[string]int64{"public.t": 9}
		}, true, `hstore in "app1".`},
		"not readable": {func(f *fakeEngine) { f.detailsErr = errors.New("no") }, false, `could not be read, so it isn't named here: "app1"; "app2"`},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeEngine{databases: []DatabaseSize{{Name: "app1", SizeBytes: 1}, {Name: "app2", SizeBytes: 1}}, rowCounts: map[string]map[string]int64{}}
			c.prepare(f)
			rec := &notesRecorder{}
			err := newOrch(t, f, nil, nil).Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, rec)
			require.Equal(t, c.fails, err != nil, "%v", err)
			require.Contains(t, strings.Join(rec.notes, "\n"), c.want)
		})
	}
}
