package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrantAndRevokeRequireFutureObjectCreator(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	body := map[string]any{
		"level": "readonly", "role": "reader",
		"database": "appdb", "schema": "public",
	}

	grant := authedRequest(t, srv, http.MethodPost, "/api/grants", token, body)
	require.Equal(t, http.StatusBadRequest, grant.Code, "body: %s", grant.Body.String())
	require.Contains(t, grant.Body.String(), "object creator role")

	revoke := authedRequest(t, srv, http.MethodDelete, "/api/grants", token, body)
	require.Equal(t, http.StatusBadRequest, revoke.Code, "body: %s", revoke.Body.String())
	require.Contains(t, revoke.Body.String(), "object creator role")
}

func TestCreateReadonlyUserRequiresFutureObjectCreator(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	rec := authedRequest(t, srv, http.MethodPost, "/api/roles/readonly", token, map[string]any{
		"username": "reader", "database": "appdb", "schema": "public",
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "object creator role")
}
