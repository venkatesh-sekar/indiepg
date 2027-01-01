package migrate

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// Package admin tells what an import makes by name and comment. It must know the
// names and the comment that this package gives.
func TestOwnNamesMatchPackageAdmin(t *testing.T) {
	const suffix = "0123456789abcdef"
	require.Regexp(t, regexp.MustCompile(admin.TempRolePattern), restoreRolePrefix+suffix)
	require.Regexp(t, regexp.MustCompile(admin.TempDatabasePattern), checkDBPrefix+suffix)
	require.Regexp(t, regexp.MustCompile(admin.TempDatabasePattern), ReplacedName("shop"))
	require.True(t, strings.HasPrefix(tempMark, admin.TempRoleComment))
	require.True(t, admin.ReservedRole(panelAdminRole) && admin.ReservedRole(panelReadOnlyRole))
	require.False(t, admin.ReservedRole("indiepg_shop_app") || admin.ReservedDatabase("indiepg_shop"))
}

// A source that runs indiepg too may have a database that is under another name for
// the time of an import or a deletion.
func TestDirect_cluster_temporaryDatabaseOfTheSource(t *testing.T) {
	const aside, lookalike = "indiepg_deleting_0123456789abcdef", "indiepg_deleting_soon"
	for _, name := range []string{aside, ReplacedName("appdb"), checkDBPrefix + "0123456789abcdef"} {
		eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}, {Name: name}}, dumpInfo: DumpInfo{SizeBytes: 1}}
		job := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}
		err := newOrch(t, eng, nil, nil).Direct(t.Context(), job, &fakeRecorder{})
		require.ErrorContains(t, err, `"`+name+`"`)
		var ce *core.Error
		require.ErrorAs(t, err, &ce)
		require.Contains(t, ce.Hint, "leave them out")
		require.Empty(t, eng.dumps)
		require.Empty(t, eng.restores)
		require.Empty(t, eng.dropped)

		job.ExcludeDatabases = []string{name}
		require.NoError(t, newOrch(t, eng, nil, nil).Direct(t.Context(), job, &fakeRecorder{}))
		require.Equal(t, []string{"appdb"}, eng.dumps)
	}
	eng := &fakeEngine{databases: []DatabaseSize{{Name: lookalike}}, dumpInfo: DumpInfo{SizeBytes: 1}}
	require.NoError(t, newOrch(t, eng, nil, nil).Direct(t.Context(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{}))
	require.Equal(t, []string{lookalike}, eng.dumps)
}

// The name of a copy that an import has just made proves nothing on a source: an app may
// have such a database. Only one that lets nobody in is taken for indiepg's own.
func TestDirect_cluster_databaseNamedLikeACopyOfAnImport(t *testing.T) {
	const name = importDBPrefix + "0123456789abcdef"
	for _, shut := range []bool{true, false} {
		eng := &fakeEngine{databases: []DatabaseSize{{Name: name}}, shut: map[string]bool{name: shut}, existing: map[string]bool{name: true}, dumpInfo: DumpInfo{SizeBytes: 1}}
		job := Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn(), Overwrite: true}
		err := newOrch(t, eng, nil, nil).Direct(t.Context(), job, &fakeRecorder{})
		if shut {
			require.ErrorContains(t, err, "its own indiepg renamed or made")
			require.Empty(t, eng.dumps)
		} else if err != nil {
			require.NotContains(t, err.Error(), "its own indiepg renamed or made")
		}
	}
}

func TestTemporary(t *testing.T) {
	const token, other = "0123456789abcdef", importDBPrefix + "fedcba9876543210"
	made := []MadeObject{
		{Kind: MadeDatabase, Token: token, Name: "shop"}, // its ID is not known yet
		{Kind: MadeDatabase, Token: "1111111111111111", Name: "blog", OID: 5},
		{Kind: MadeDatabase, Token: "2222222222222222", Name: other, OID: 6}, // imported under this name
		{Kind: MadeOriginal, Token: "3333333333333333", Name: "wiki", OID: 7},
		{Kind: MadeRole, Token: "4444444444444444", Name: "app", OID: 8},
	}
	for _, c := range []struct {
		name string
		oid  uint32
		want bool
	}{
		{importDBPrefix + token, 9, true}, {importDBPrefix + token, 0, true}, {"shop", 9, false},
		{other, 5, true}, {"blog", 5, false}, {other, 6, false}, {other, 7, true}, {other, 8, false}, {other, 0, false}, {other, 9, false},
	} {
		require.Equal(t, c.want, Temporary(made, c.name, c.oid), "%s %d", c.name, c.oid)
	}
}

// An original with nothing in it is only given a random name, so that the import doesn't
// wait for its DROP DATABASE. One that is replaced with what it holds goes at once, and so
// does every original when nobody would come back for it.
func TestEmptyOriginalIsRemovedLater(t *testing.T) {
	for name, tc := range map[string]struct {
		overwrite, trusted, ledger, later bool
	}{
		"into an empty database":                     {ledger: true, later: true},
		"trusted, into an empty database":            {ledger: true, trusted: true, later: true},
		"replaced":                                   {ledger: true, overwrite: true},
		"into an empty database, without the ledger": {},
	} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{existing: map[string]bool{"shop": true}, dumpInfo: DumpInfo{SizeBytes: 1}}
			aside := ReplacedName("shop")
			l := &memLedger{}
			o := newOrch(t, eng, nil, nil)
			o.trusted = tc.trusted
			if tc.ledger {
				o.ledger, o.source = l, "system 1"
			}
			sw, err := o.restoreSingle(t.Context(), tgtConn(), "shop", "/tmp/x.dump", tc.overwrite, nil)
			require.NoError(t, err)
			o.commitTarget(t.Context(), tgtConn(), sw)
			require.False(t, eng.isExisting(aside))
			if !tc.later {
				require.Contains(t, eng.dropped, aside)
				require.Empty(t, l.made)
				return
			}
			require.NotContains(t, eng.dropped, aside)
			require.Len(t, l.made, 1)
			m := l.made[0]
			require.Equal(t, MadeObject{Token: m.Token, Kind: MadeEmpty, Name: "shop", OID: sw.original, Cluster: here, Source: o.source}, m)
			require.Equal(t, [2]string{aside, importDBPrefix + m.Token}, eng.renames[len(eng.renames)-1])
			require.Equal(t, []string{importDBPrefix + m.Token}, eng.renamedShut, "its logins still get in")
			require.True(t, Temporary(l.made, importDBPrefix+m.Token, m.OID))

			left, gone, err := Leftovers(t.Context(), eng, tgtConn(), l.made, func(int64) bool { return false })
			require.NoError(t, err)
			require.Empty(t, gone)
			require.Len(t, left, 1)
			require.True(t, left[0].Nameless() && !left[0].Open, "%+v", left[0])

			require.NoError(t, eng.RenameDatabase(t.Context(), tgtConn(), importDBPrefix+m.Token, "mine"))
			left, gone, err = Leftovers(t.Context(), eng, tgtConn(), l.made, func(int64) bool { return false })
			require.NoError(t, err)
			require.Empty(t, left, "somebody took it")
			require.Len(t, gone, 1)
		})
	}
}

// The scratch database of a check is on record before it exists, until it is gone.
func TestTrialIsOnRecordFirst(t *testing.T) {
	for _, stays := range []bool{false, true} {
		eng, l := &fakeEngine{existing: map[string]bool{}}, &memLedger{}
		o := newOrch(t, eng, nil, nil)
		o.ledger = l
		name := ""
		require.NoError(t, o.trial(t.Context(), tgtConn(), func(scratch string) error {
			name = scratch
			require.True(t, Temporary(l.made, scratch, 0), "%s is not on record", scratch)
			eng.existing[scratch] = stays
			return nil
		}))
		require.Equal(t, stays, Temporary(l.made, name, 0))
	}
}
