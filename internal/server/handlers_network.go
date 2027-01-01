package server

import (
	"net/http"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

const (
	privateNetworkConfirm = "NETWORK"
	publicNetworkConfirm  = "EXPOSE"
)

type networkUpdateRequest struct {
	Mode    string `json:"mode"`
	Confirm string `json:"confirm"`
}

func (s *Server) handleGetNetwork(w http.ResponseWriter, r *http.Request) {
	status, err := s.pg.NetworkStatus(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, status)
}

func (s *Server) handleUpdateNetwork(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, packageTimeout)
	defer cancel()
	var req networkUpdateRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	switch req.Mode {
	case "local":
	case "private":
		if req.Confirm != privateNetworkConfirm {
			writeError(w, core.NewSafetyError("open PostgreSQL to private networks", []string{"confirm=NETWORK"}, "private network access requires confirmation"))
			return
		}
	case "public":
		if req.Confirm != publicNetworkConfirm {
			writeError(w, core.NewSafetyError("open PostgreSQL to the internet", []string{"confirm=EXPOSE"}, "public network access requires confirmation"))
			return
		}
	default:
		writeError(w, core.ValidationError("unknown database network mode %q", req.Mode))
		return
	}
	unlock, err := s.lockPostgresSettings(ctx) // it may restart Postgres
	if err != nil {
		writeError(w, err)
		return
	}
	defer unlock()
	result, err := s.pg.ConfigureNetwork(ctx, req.Mode)
	if err != nil {
		s.audit(ctx, "configure_database_network", req.Mode, "failure", "database network change failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "configure_database_network", req.Mode, "success", "database network changed", "")
	writeData(w, http.StatusOK, result)
}
