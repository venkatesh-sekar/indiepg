package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNetworkEndpointsRequireAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	get := authedRequest(t, srv, http.MethodGet, "/api/network", "invalid", nil)
	require.Equal(t, http.StatusUnauthorized, get.Code)
	put := authedRequest(t, srv, http.MethodPut, "/api/network", "invalid", map[string]any{"mode": "public", "confirm": "EXPOSE"})
	require.Equal(t, http.StatusUnauthorized, put.Code)
}

func TestNetworkUpdateRequiresServerSideConfirmationBeforeIO(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)

	private := authedRequest(t, srv, http.MethodPut, "/api/network", token, map[string]any{"mode": "private"})
	require.Equal(t, http.StatusConflict, private.Code, "body: %s", private.Body.String())
	require.Contains(t, private.Body.String(), "confirm=NETWORK")

	public := authedRequest(t, srv, http.MethodPut, "/api/network", token, map[string]any{"mode": "public", "confirm": "NETWORK"})
	require.Equal(t, http.StatusConflict, public.Code, "body: %s", public.Body.String())
	require.Contains(t, public.Body.String(), "confirm=EXPOSE")
}

func TestNetworkUpdateRejectsUnknownModeBeforeIO(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	rec := authedRequest(t, srv, http.MethodPut, "/api/network", token, map[string]any{"mode": "office"})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}
