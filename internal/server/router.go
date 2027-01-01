package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// buildRouter composes the chi router: global middleware, the public health and
// auth endpoints, the authenticated /api surface, and the SPA fallback for
// everything else. The route table is the contract the SPA talks to.
func (s *Server) buildRouter() http.Handler {
	r := chi.NewRouter()

	// Global middleware (outermost first): recover from panics, attach a
	// request id, set security headers, then log.
	r.Use(s.recoverer)
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(securityHeaders)
	r.Use(s.accessLog)

	// Public, unauthenticated endpoints used by load balancers and the login
	// screen. /healthz is liveness; /readyz checks the store.
	r.Get("/healthz", s.handleLiveness)
	r.Get("/readyz", s.handleReadiness)

	// JSON API. Everything under /api except the login/status endpoints
	// requires a valid session.
	r.Route("/api", func(api chi.Router) {
		// Public auth endpoints.
		api.Post("/auth/login", s.handleLogin)
		api.Post("/auth/logout", s.handleLogout)
		api.Get("/auth/status", s.handleAuthStatus)

		// Authenticated endpoints.
		api.Group(func(pr chi.Router) {
			pr.Use(s.requireAuth)

			pr.Get("/version", s.handleVersion)
			pr.Get("/instance", s.handleInstance)
			pr.Get("/health", s.handleHealth)
			pr.Get("/auth/whoami", s.handleWhoami)

			pr.Get("/config", s.handleGetConfig)
			pr.Put("/config", s.handleUpdateConfig)
			pr.Get("/network", s.handleGetNetwork)
			pr.Put("/network", s.handleUpdateNetwork)

			// Host-sized tuning surface (read-only): applied settings + the
			// recommendation for each workload profile.
			pr.Get("/tuning", s.handleGetTuning)
			// Apply a workload profile: the deliberate, system-mutating action that
			// resizes shared_buffers/max_connections and restarts Postgres (with
			// rollback to last-known-good). CSRF-gated POST behind requireAuth.
			pr.Post("/tuning/apply", s.handleApplyTuning)

			// Opt-in PgBouncer pooler: read-only status, plus the deliberate,
			// system-mutating enable action (installs + starts the service).
			pr.Get("/pooler", s.handleGetPoolerStatus)
			pr.Put("/pooler", s.handlePoolerEnable)
			pr.Post("/pooler/enable", s.handlePoolerEnable)
			pr.Post("/pooler/disable", s.handlePoolerDisable)

			pr.Get("/audit", s.handleListAudit)

			// Dashboard (host + Postgres telemetry snapshot).
			pr.Get("/dashboard", s.handleDashboard)
			pr.Get("/analytics", s.handleAnalytics)

			// Query box (read-only, guard-enforced).
			pr.Post("/query", s.handleQuery)

			// Databases.
			pr.Get("/databases", s.handleListDatabases)
			pr.Post("/databases", s.handleCreateDatabase)
			pr.Post("/databases/new-app", s.handleNewApp)
			pr.Post("/databases/{name}/schemas", s.handleCreateSchema)
			pr.Get("/databases/{name}/deletion", s.handleGetDeletion)
			pr.Delete("/databases/{name}", s.handleDropDatabase)
			// Grant the panel's own read-only role browse access to a database
			// (SELECT/USAGE/CONNECT only; idempotent; audited).
			pr.Post("/databases/{name}/panel-read", s.handleRepairPanelRead)

			// Table explorer (read-only browsing on the readonly role): the
			// per-database table list and filtered/sorted/paginated row pages.
			// POST for the rows because the request is a structured body, but
			// it never mutates — the server builds parameter-bound SQL only.
			pr.Get("/databases/{name}/tables", s.handleListTables)
			pr.Post("/databases/{name}/table-rows", s.handleTableRows)

			// Extensions (per-database): list installed + available, install
			// (tiered: plain / apt package / preload+restart), update, and drop.
			pr.Get("/extensions", s.handleListExtensions)
			pr.Post("/extensions", s.handleInstallExtension)
			pr.Post("/extensions/{name}/update", s.handleUpdateExtension)
			pr.Delete("/extensions/{name}", s.handleDropExtension)

			// PostgreSQL version & upgrades. Read endpoints (version, upgrade
			// status) are synchronous; the mutating operations (minor upgrade,
			// major start, finalize, rollback) run async behind a single global
			// lock and are polled via GET /pg/upgrade/status. Major preflight is
			// synchronous (its contract is an inline checks+preview body).
			pr.Get("/pg/version", s.handleGetPGVersion)
			pr.Get("/pg/upgrade/status", s.handleUpgradeStatus)
			pr.Post("/pg/upgrade/minor", s.handleMinorUpgrade)
			pr.Post("/pg/upgrade/major/preflight", s.handleMajorPreflight)
			pr.Post("/pg/upgrade/major/start", s.handleMajorUpgradeStart)
			pr.Post("/pg/upgrade/finalize", s.handleUpgradeFinalize)
			pr.Post("/pg/upgrade/rollback", s.handleUpgradeRollback)

			// Roles & grants.
			pr.Get("/connection-info", s.handleGetConnectionInfo)
			pr.Get("/roles", s.handleListRoles)
			pr.Post("/roles", s.handleCreateRole)
			pr.Post("/roles/readonly", s.handleCreateReadonlyUser)
			pr.Post("/roles/{role}/rotate", s.handleRotatePassword)
			pr.Delete("/roles/{role}", s.handleDropRole)
			pr.Post("/grants", s.handleGrant)
			pr.Delete("/grants", s.handleRevoke)

			// Backups & restore.
			pr.Get("/backups", s.handleListBackups)
			pr.Post("/backups/run", s.handleRunBackup)
			pr.Post("/backups/restore", s.handleRestore)
			pr.Post("/backups/restore-test", s.handleRestoreTest)

			// Alerts (rules + notification channels).
			pr.Get("/alerts", s.handleGetAlerts)
			pr.Put("/alerts/rules", s.handleSaveAlertRule)
			pr.Delete("/alerts/rules/{id}", s.handleDeleteAlertRule)
			pr.Put("/alerts/channels", s.handleSaveAlertChannel)
			pr.Post("/alerts/channels/test", s.handleTestAlertChannel)

			// Migration. Two modes share one local-store job engine the UI polls:
			//   - Direct pull (single-db/cluster): pg_dump/pg_restore against a
			//     user-supplied source into this panel's Postgres. Needs NO S3.
			//   - ssh-less handshake (sessions): two panels coordinate via a shared
			//     S3 bucket. The session endpoints are the ONLY ones that require S3.
			pr.Get("/migrate", s.handleListMigrations)
			pr.Get("/migrate/leftovers", s.handleListLeftovers)
			pr.Post("/migrate/leftovers/remove", s.handleRemoveLeftover)
			pr.Get("/migrate/{id}", s.handleGetMigration)
			pr.Post("/migrate/single-db", s.handleMigrateSingleDB)
			pr.Post("/migrate/cluster", s.handleMigrateCluster)
			pr.Post("/migrate/sessions", s.handleCreateMigrationSession)
			pr.Get("/migrate/sessions/{code}", s.handleGetMigrationSession)
			pr.Post("/migrate/sessions/{code}/export", s.handleExportMigrationSession)
			pr.Delete("/migrate/sessions/{code}", s.handleCancelMigrationSession)

			//   - Drop-off link (drops): the panel mints two presigned S3 PUT URLs;
			//     a source the panel cannot reach pushes one database's dump +
			//     meta.json to them via curl|sh, then the panel imports from S3.
			//     Requires S3 (same honest nil-transport rule as the sessions).
			pr.Get("/migrate/drops", s.handleListDropoffs)
			pr.Post("/migrate/drops", s.handleCreateDropoff)
			pr.Get("/migrate/drops/{code}", s.handleGetDropoff)
			pr.Post("/migrate/drops/{code}/start", s.handleStartDropoff)
			pr.Delete("/migrate/drops/{code}", s.handleCancelDropoff)
		})
	})

	// Anything not matched above is handed to the SPA (client-side routing).
	r.NotFound(s.spa.ServeHTTP)
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		// For API paths a wrong method should be a JSON 405, not the SPA.
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})

	return r
}
