package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// After the change of a password only the answer has the new one, so the change
// must not start when the answer could come too late.
func TestMayRotate(t *testing.T) {
	const role = "myapp_app"
	within := func(d time.Duration) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		t.Cleanup(cancel)
		return ctx
	}
	gone, leave := context.WithCancel(t.Context())
	leave()

	require.NoError(t, mayRotate(within(changeTimeout), t.Context(), role))
	require.NoError(t, mayRotate(t.Context(), t.Context(), role), "without a limit there is time")
	require.Greater(t, changeTimeout, 2*rotationTail, "a short wait for other work must not stop a rotation")

	err := mayRotate(within(changeTimeout), gone, role)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.ErrorContains(t, err, "the page was closed before")

	for _, left := range []time.Duration{rotationTail - time.Second, 0} {
		err := mayRotate(within(left), t.Context(), role)
		require.Equal(t, oplock.CodeBusy, core.CodeOf(err), "%s left", left)
		require.ErrorContains(t, err, `the password of "myapp_app" was not changed`)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	lifted bool
}

func (d *deadlineRecorder) SetWriteDeadline(until time.Time) error {
	d.lifted = d.lifted || until.IsZero()
	return nil
}

// An answer that has the only copy of a password is not cut off by the server's
// write timeout.
func TestAnswersWithAPasswordAreNotCutOff(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	for _, c := range []change{
		{"POST", "/api/databases/new-app", map[string]any{"database": "myapp"}},
		{"POST", "/api/roles", map[string]any{"username": "myapp_job", "can_login": true, "generate_password": true}},
		{"POST", "/api/roles/readonly", map[string]any{"username": "reader", "database": "myapp"}},
		{"POST", "/api/roles/myapp_app/rotate", nil},
	} {
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		srv.Handler().ServeHTTP(w, request(t, t.Context(), token, c))
		require.NotEqual(t, http.StatusUnauthorized, w.Code, c)
		require.True(t, w.lifted, "%s: status %d", c, w.Code)
	}
}
