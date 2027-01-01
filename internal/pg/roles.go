package pg

import (
	"context"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// RoleInfo describes one cluster role for the roles list.
type RoleInfo struct {
	Name        string
	CanLogin    bool
	IsSuperuser bool
	MemberOf    []string
	// UnfinishedDeletion is the deleted database that the role was to go with.
	UnfinishedDeletion string
}

// listRolesSQL lists roles with their login/superuser flags and the group roles
// each is a direct member of. PostgreSQL's pg_* defaults are excluded in SQL;
// ListRoles also removes panel-protected roles so the UI cannot offer operator
// actions that the backend must reject.
var listRolesSQL = `
SELECT r.rolname,
       r.rolcanlogin,
       r.rolsuper,
       COALESCE(
         ARRAY(
           SELECT g.rolname
           FROM pg_catalog.pg_auth_members m
           JOIN pg_catalog.pg_roles g ON g.oid = m.roleid
           WHERE m.member = r.oid
           ORDER BY g.rolname
         ),
         '{}'
       ) AS member_of,
       COALESCE(` + admin.UnfinishedDeletion("r.oid") + `, '')
FROM pg_catalog.pg_roles r
WHERE r.rolname NOT LIKE 'pg\_%'
ORDER BY r.rolname`

// ListRoles returns the cluster's roles using the read-only pool.
func (m *Manager) ListRoles(ctx context.Context) ([]RoleInfo, error) {
	pool := m.ReadPool()
	if pool == nil {
		return nil, core.InternalError("pg: not connected").
			WithHint("call Connect before ListRoles")
	}

	rows, err := pool.Query(ctx, listRolesSQL)
	if err != nil {
		return nil, core.InternalError("pg: listing roles").Wrap(err)
	}
	defer rows.Close()

	var out []RoleInfo
	for rows.Next() {
		var r RoleInfo
		if err := rows.Scan(&r.Name, &r.CanLogin, &r.IsSuperuser, &r.MemberOf, &r.UnfinishedDeletion); err != nil {
			return nil, core.InternalError("pg: scanning role row").Wrap(err)
		}
		if reservedRoles[r.Name] {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, core.InternalError("pg: reading roles").Wrap(err)
	}
	return out, nil
}
