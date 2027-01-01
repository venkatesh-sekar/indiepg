//go:build integration

package migrate

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// An import creates databases from template1 as well, over psql, whose error
// text depends on the server's language.
func TestImportWaitsForTemplate1Integration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	name := fmt.Sprintf("tplimport%d", time.Now().UnixNano()%1_000_000)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name) })
	other := env.connect(t, env.tgt, "postgres", env.pw, "template1")
	execAll(t, other, "SET application_name = 'a lost shell'")

	eng := env.orch(t).engine
	err := eng.CreateDatabase(ctx, env.tgt, name, "")
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err), "%v", err)
	require.ErrorContains(t, err, `login "postgres" ("a lost shell", from `)

	left := make(chan struct{})
	go func() {
		defer close(left)
		time.Sleep(8 * time.Second)
		_ = other.Close(ctx)
	}()
	err = eng.CreateDatabase(ctx, env.tgt, name, "")
	<-left
	require.NoError(t, err)
}
