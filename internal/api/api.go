// Package api serves the Fabric control plane: /v1 workspaces, items, role
// assignments, and long-running operations, with Fabric-shaped errors and
// workspace RBAC enforced from the validated bearer principal.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"

	"github.com/calvinchengx/fabric-emulator/internal/akv"
	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/entra"
	"github.com/calvinchengx/fabric-emulator/internal/onelake"
	"github.com/calvinchengx/fabric-emulator/internal/store"
	"github.com/calvinchengx/fabric-emulator/internal/warehouse"
	"time"
)

// API bundles the dependencies of the /v1 surface.
type API struct {
	// loadMu serializes table loads: two commits racing for one Delta version
	// would otherwise both succeed and one would be lost.
	loadMu sync.Mutex

	// mwc holds the MWC tokens issued for XMLA, each bound to its principal.
	mwc mwcTokens

	Store *store.Store
	Auth  *auth.Validator
	// PBIAuth validates the Power BI-audience tokens the executeQueries endpoint
	// requires (nil disables the endpoint with a 501).
	PBIAuth *auth.Validator
	// Entra drives workspace-identity provisioning in entra-emulator (nil
	// disables the identity endpoints with a 503).
	Entra *entra.Client
	// AKV resolves a credential's KeyVaultSecretReference against a
	// Key Vault data plane (azure-keyvault-emulator in the family compose).
	AKV *akv.Client
	// MirrorItem snapshots a Fabric SQL Database's SQL tables to OneLake Delta
	// (the mirroring). Wired by the server when a warehouse SQL backend is set;
	// nil → the refresh-mirror endpoint 501s.
	MirrorItem func(ctx context.Context, itemID string) error
	// ExternalDelta reads an ADLS Gen2, Amazon S3 or Dataverse shortcut's Delta
	// table (*onelake.Service satisfies it), so a lakehouse's SQL analytics
	// endpoint refresh (refreshMetadata) can reflect those alongside OneLake
	// tables and shortcuts (docs/61). Nil is a valid, always-set-before-use zero
	// value: it just means those tables are not among the ones reflected.
	ExternalDelta warehouse.ExternalDelta
	// LoadSource reads the files a Lakehouse Load Table names, following
	// shortcuts as a data-plane read does. New gives it one over the same store;
	// the server replaces that with the service answering the data plane.
	LoadSource *onelake.Service
	// Airflow runs ApacheAirflowJob DAGs on an attached upstream Airflow
	// instance. Nil preserves an honest AirflowNotConfigured failure.
	Airflow AirflowRuntime
	// ForceLRO makes every API documenting both a synchronous and an
	// asynchronous outcome answer the asynchronous one — getDefinition (200 vs
	// 202), createItem (201 vs 202) and git/initializeConnection (200 vs 202).
	// Real Fabric does both in each case and
	// a real tenant was measured taking the async branch of both, so a client
	// that only ever meets the synchronous answer here has an untested path a
	// tenant will take. See config.ForceLRO for why it is off by default.
	ForceLRO bool

	// NameReservation holds a deleted display name before it can be reused.
	// Zero frees it immediately (see config.NameReservation).
	NameReservation time.Duration
	// WebActivityStub records a Web activity as Succeeded WITHOUT calling
	// anything — what the emulator used to do unconditionally. Off by default,
	// because a fabricated success is the dangerous version: a pipeline
	// branching on the response goes green here and behaves differently in
	// Fabric. On for a CI leg that must not reach the network.
	WebActivityStub bool
	// WebHTTP is the client Web activities use. Nil uses a shared default;
	// tests substitute one.
	WebHTTP *http.Client
	// MLflowURL is an attached real MLflow tracking/model-registry server. The
	// API authenticates and workspace-namespaces traffic before proxying it.
	MLflowURL  *url.URL
	MLflowHTTP *http.Client
	// KQLURL is an attached real Kusto engine (Microsoft's kustainer, or any
	// ADX/Eventhouse cluster) backing the Real-Time Intelligence surface. Nil
	// → the Kusto routes 501. KQLAuth validates the Kusto-audience tokens
	// those routes require.
	KQLURL  *url.URL
	KQLHTTP *http.Client
	KQLAuth *auth.Validator
	// DAXURL is an attached DAX pump in front of msmdsrv (docs/52). Nil
	// keeps the in-process bounded evaluator. DAXHTTP is the client;
	// tests substitute one. daxDeployed remembers the TMSL hash last
	// accepted for an item so a second query does not republish.
	DAXURL      *url.URL
	DAXHTTP     *http.Client
	daxMu       sync.Mutex
	daxDeployed map[string]string
	// KafkaBootstrap is an attached Apache Kafka broker (host:port) backing
	// Eventstream execution. Empty → Spark resolution, consume, and Custom
	// produce 501. Kafka is the client; tests substitute a fake.
	KafkaBootstrap string
	Kafka          KafkaBroker
	// kqlDatabases remembers which engine-side databases have been created,
	// guarded by kqlMu — separate from the fault mutex below so a slow engine
	// call never blocks an unrelated request.
	kqlMu        sync.Mutex
	kqlDatabases map[string]bool
	// SQLDB returns the real SQL Server connection for a Warehouse/SQLDatabase
	// item (preparing its database first). Wired by the server when a warehouse
	// SQL backend is set; nil → the pipeline Script/StoredProcedure activities
	// fail loudly (no SQL engine attached).
	SQLDB func(ctx context.Context, itemID string) (*sql.DB, error)
	// LakehouseDB returns the SQL Server connection backing a Lakehouse's SQL
	// ANALYTICS endpoint, preparing its database first. Distinct from SQLDB,
	// which refuses a Lakehouse on purpose (see lakehouseDBFor). nil → the
	// refreshMetadata route answers an honest 501.
	LakehouseDB func(ctx context.Context, itemID string) (*sql.DB, error)
	// SQLDBAs returns a Lakehouse's analytics endpoint or a Warehouse's
	// database logged into AS the principal, provisioned and access-checked the
	// way a relayed connection is (docs/59). The caller closes it. nil → Direct
	// Lake on SQL is refused by name.
	SQLDBAs func(ctx context.Context, itemID, principalID string) (*sql.DB, error)
	// SQLExecAs runs one T-SQL batch on a Warehouse or a lakehouse's SQL
	// analytics endpoint AS the principal, by the TDS wire's own route,
	// refusals, dialect and observers, and returns its last result set with at
	// most maxRows rows. nil → no SQL engine is attached, and Fabric's Data
	// Warehouse MCP server says so.
	SQLExecAs func(ctx context.Context, itemID, principalID, query string, maxRows int) (*SQLBatchResult, error)
	// SwitchDataAccessMode applies a SQL analytics endpoint's change of data
	// access mode to the engine and records it (docs/60). nil → no SQL engine is
	// attached, and the mode is only recorded.
	SwitchDataAccessMode func(ctx context.Context, endpoint, lakehouse *store.Item, to string) error
	// refreshes is per-dataset refresh history for the Power BI refresh
	// endpoints. In memory on purpose — see refreshes.go.
	refreshes refreshLog
	// scans holds completed admin metadata scans — see scanner.go.
	scans scanStore
	// SQLEndpointPort is the port the warehouse TDS listener serves on, used to
	// advertise a Warehouse's connectionString. Empty → a Warehouse reports no
	// connection string, which is honest: there is no SQL endpoint to connect
	// to when FABRIC_SQL_TDS_ADDR is unset.
	SQLEndpointPort string
	// webhookWaits holds parked WebHook activities: callback token -> the
	// channel that resumes the pipeline goroutine. In-memory on purpose — a
	// parked pipeline dies with the process, and pretending otherwise would be
	// a durability claim the emulator cannot honour.
	webhookWaits sync.Map
	// DatabricksURL, when set, is the workspace Databricks activities submit
	// to (databricks-emulator). Empty keeps local Spark-agent termination.
	DatabricksURL   string
	DatabricksToken string
	DatabricksHTTP  *http.Client

	// CustomActivityShell enables the Custom (Azure Batch) activity's shell
	// execution (the production default). False refuses by name so no command
	// reaches the agent — FABRIC_CUSTOM_ACTIVITY=off. See config.CustomActivityShell.
	CustomActivityShell bool
	// RetryAfterSeconds is advertised on 202 responses.
	RetryAfterSeconds int
	// LRODelaySeconds is virtual seconds an operation stays Running.
	LRODelaySeconds int64
	// ListPageSize is the server's list page size (see pagination.go): 0 uses
	// DefaultListPageSize, negative disables paging.
	ListPageSize int

	// livy reverse-proxies the Livy endpoint to a real Spark backend
	// (nil = Livy routes 501). livyBackend is the same backend as a base URL,
	// used to open/tear down backend sessions for HC REPLs directly.
	livy        *httputil.ReverseProxy
	livyBackend *url.URL
	hcHTTP      *http.Client
	// livyAgent, when set, makes the emulator terminate the Livy protocol
	// itself and drive a Spark statement-executor agent (real interactive
	// sessions without an Apache Livy server). livyNativeState holds its
	// in-memory session/statement state.
	livyAgent *url.URL
	// tenantAdmins are the principal ids (oid or appid) the operator declared
	// Fabric administrators. Configuration rather than inference — see
	// tenantadmin.go for why a claim must not decide this.
	tenantAdmins    []string
	livyNativeState *livyManager
	// hc holds high-concurrency Livy session-packing state (lazily created).
	hc *hcManager

	// tickMu serialises scheduler/event-trigger evaluation so two concurrent
	// evaluations cannot read the same high-water mark and start the same run
	// twice. Separate from the fault mutex: an evaluation can execute a whole
	// pipeline, and must not block unrelated requests for that long.
	tickMu sync.Mutex
	// admitMu serialises capacity admission (count active + create/queue) so
	// two concurrent submits cannot both see a free slot when max is 1.
	admitMu sync.Mutex

	// firing breaks event-trigger cycles — see internal/api/triggers.go.
	firing firingSet

	// Fault switches (set via the /_emulator control surface).
	mu        sync.Mutex
	failNext  int   // force the next N operations to Failed
	lroDelay  int64 // -1 = unset, otherwise overrides LRODelaySeconds
	rejectAll int   // force the next N requests to 500
}

// New constructs the API.
// ListPageSize is the server's list page size: 0 uses DefaultListPageSize,
// negative disables paging. Set it small to force clients through the
// continuation-token loop (see internal/api/pagination.go).
func New(st *store.Store, v *auth.Validator, retryAfter int, lroDelay int64) *API {
	return &API{Store: st, Auth: v, RetryAfterSeconds: retryAfter, LRODelaySeconds: lroDelay, lroDelay: -1,
		LoadSource: onelake.New(st, nil)}
}

// SetTenantAdmins declares which principals are Fabric administrators. Empty
// means nobody is: every mutating /v1/admin call is then refused, which is the
// honest default for an emulator nobody has configured — the alternative
// (everyone is an admin) is what this gate exists to end.
func (a *API) SetTenantAdmins(ids []string) { a.tenantAdmins = ids }

// Register mounts the /v1 routes on mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/workspaces", a.withAuth(a.listWorkspaces))
	mux.HandleFunc("POST /v1/workspaces", a.withAuth(a.createWorkspace))
	mux.HandleFunc("GET /v1/workspaces/{wid}", a.withAuth(a.getWorkspace))
	mux.HandleFunc("PATCH /v1/workspaces/{wid}", a.withAuth(a.updateWorkspace))
	mux.HandleFunc("DELETE /v1/workspaces/{wid}", a.withAuth(a.deleteWorkspace))

	mux.HandleFunc("GET /v1/workspaces/{wid}/roleAssignments", a.withAuth(a.listRoleAssignments))
	mux.HandleFunc("POST /v1/workspaces/{wid}/roleAssignments", a.withAuth(a.createRoleAssignment))
	mux.HandleFunc("GET /v1/workspaces/{wid}/roleAssignments/{raid}", a.withAuth(a.getRoleAssignment))
	mux.HandleFunc("PATCH /v1/workspaces/{wid}/roleAssignments/{raid}", a.withAuth(a.updateRoleAssignment))
	mux.HandleFunc("DELETE /v1/workspaces/{wid}/roleAssignments/{raid}", a.withAuth(a.deleteRoleAssignment))

	mux.HandleFunc("GET /v1/workspaces/{wid}/items", a.withAuth(a.listItems))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items", a.withAuth(a.createItem))
	mux.HandleFunc("GET /v1/workspaces/{wid}/items/{iid}", a.withAuth(a.getItem))
	mux.HandleFunc("POST /v1/workspaces/{wid}/sqlEndpoints/{epid}/refreshMetadata",
		a.withAuth(a.refreshSQLEndpointMetadata))
	// Emulator-native: Fabric switches data access mode only in the portal
	// (docs/60), so this is authenticated and gated as the portal is.
	mux.HandleFunc("GET /v1/workspaces/{wid}/sqlEndpoints/{epid}/_emulator/dataAccessMode",
		a.withAuth(a.getDataAccessMode))
	mux.HandleFunc("PUT /v1/workspaces/{wid}/sqlEndpoints/{epid}/_emulator/dataAccessMode",
		a.withAuth(a.putDataAccessMode))
	mux.HandleFunc("POST /v1/workspaces/{wid}/lakehouses/{iid}/tables/{table}/load", a.withAuth(a.loadTable))
	mux.HandleFunc("PATCH /v1/workspaces/{wid}/items/{iid}", a.withAuth(a.updateItem))
	mux.HandleFunc("DELETE /v1/workspaces/{wid}/items/{iid}", a.withAuth(a.deleteItem))

	mux.HandleFunc("POST /v1/workspaces/{wid}/items/bulkMove", a.withAuth(a.bulkMoveItems))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/move", a.withAuth(a.moveItem))
	// OneLake security roles. Authoring is control-plane by design: OneLake is
	// ADLS-compatible for reads and deliberately not for permissions.
	mux.HandleFunc("GET /v1/workspaces/{wid}/items/{iid}/dataAccessRoles", a.withAuth(a.listDataAccessRoles))
	mux.HandleFunc("PUT /v1/workspaces/{wid}/items/{iid}/dataAccessRoles", a.withAuth(a.putDataAccessRoles))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/getDefinition", a.withAuth(a.getDefinition))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/updateDefinition", a.withAuth(a.updateDefinition))

	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances", a.withAuth(a.createJobInstance))
	mux.HandleFunc("GET /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}", a.withAuth(a.getJobInstance))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/cancel", a.withAuth(a.cancelJobInstance))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/queryactivityruns", a.withAuth(a.queryActivityRuns))
	mux.HandleFunc("GET /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/notebookRun", a.withAuth(a.getNotebookRun))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/notebookRunResult", a.withAuth(a.reportNotebookRun))
	// No withAuth: the token in the path IS the credential, as ADF's own
	// callBackUri embeds its — an external receiver has no Fabric token.
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/webhookcallbacks/{token}", a.webhookCallbackHandler)
	mux.HandleFunc("GET /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/sparkJobRun", a.withAuth(a.getSparkJobRun))
	mux.HandleFunc("POST /v1/workspaces/{wid}/items/{iid}/jobs/instances/{jid}/sparkJobRunResult", a.withAuth(a.reportSparkJobRun))
	mux.HandleFunc("GET /v1/workspaces/{wid}/lineage", a.withAuth(a.listLineage))
	// Emulator-native: an engine that is not a queued notebook run reports what
	// it moved, so an interactive step reaches the graph too (reportlineage.go).
	mux.HandleFunc("POST /v1/workspaces/{wid}/lineage", a.withAuth(a.reportLineage))
	mux.HandleFunc("POST /v1/workspaces/{wid}/sqlDatabases/{iid}/refreshMirror", a.withAuth(a.refreshMirror))
	mux.HandleFunc("POST /v1/workspaces/{wid}/mirroredDatabases/{iid}/refreshMirror", a.withAuth(a.refreshMirroredDatabase))

	mux.HandleFunc("POST /v1/workspaces/{wid}/git/connect", a.withAuth(a.gitConnect))
	mux.HandleFunc("POST /v1/workspaces/{wid}/git/initializeConnection", a.withAuth(a.gitInitializeConnection))
	mux.HandleFunc("GET /v1/workspaces/{wid}/git/status", a.withAuth(a.gitStatus))
	mux.HandleFunc("POST /v1/workspaces/{wid}/git/commitToGit", a.withAuth(a.gitCommitToGit))
	mux.HandleFunc("POST /v1/workspaces/{wid}/git/updateFromGit", a.withAuth(a.gitUpdateFromGit))
	mux.HandleFunc("POST /v1/workspaces/{wid}/git/disconnect", a.withAuth(a.gitDisconnect))
	mux.HandleFunc("GET /v1/workspaces/{wid}/git/myGitCredentials", a.withAuth(a.gitMyCredentials))

	mux.HandleFunc("GET /v1/connections", a.withAuth(a.listConnections))
	mux.HandleFunc("POST /v1/connections", a.withAuth(a.createConnection))

	mux.HandleFunc("GET /v1/workspaces/{wid}/folders", a.withAuth(a.listFolders))
	mux.HandleFunc("POST /v1/workspaces/{wid}/folders", a.withAuth(a.createFolder))
	mux.HandleFunc("GET /v1/workspaces/{wid}/folders/{fid}", a.withAuth(a.getFolder))
	mux.HandleFunc("PATCH /v1/workspaces/{wid}/folders/{fid}", a.withAuth(a.updateFolder))
	mux.HandleFunc("DELETE /v1/workspaces/{wid}/folders/{fid}", a.withAuth(a.deleteFolder))
	mux.HandleFunc("POST /v1/workspaces/{wid}/folders/{fid}/move", a.withAuth(a.moveFolder))

	mux.HandleFunc("GET /v1/capacities", a.withAuth(a.listCapacities))
	mux.HandleFunc("POST /v1/workspaces/{wid}/assignToCapacity", a.withAuth(a.assignToCapacity))
	mux.HandleFunc("POST /v1/workspaces/{wid}/unassignFromCapacity", a.withAuth(a.unassignFromCapacity))

	mux.HandleFunc("POST /v1/workspaces/{wid}/provisionIdentity", a.withAuth(a.provisionIdentity))
	mux.HandleFunc("POST /v1/workspaces/{wid}/deprovisionIdentity", a.withAuth(a.deprovisionIdentity))

	// Deployment pipelines (docs/23) — D0 model + read, D1 assignment +
	// pairing, D2 Deploy Stage Content over the existing LRO engine. The
	// role-assignment CRUD (D3).
	mux.HandleFunc("GET /v1/deploymentPipelines", a.withAuth(a.listDeploymentPipelines))
	mux.HandleFunc("POST /v1/deploymentPipelines", a.withAuth(a.createDeploymentPipeline))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}", a.withAuth(a.getDeploymentPipeline))
	mux.HandleFunc("PATCH /v1/deploymentPipelines/{pid}", a.withAuth(a.updateDeploymentPipeline))
	mux.HandleFunc("DELETE /v1/deploymentPipelines/{pid}", a.withAuth(a.deleteDeploymentPipeline))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/stages", a.withAuth(a.listDeploymentStages))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/stages/{sid}", a.withAuth(a.getDeploymentStage))
	mux.HandleFunc("PATCH /v1/deploymentPipelines/{pid}/stages/{sid}", a.withAuth(a.updateDeploymentStage))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/stages/{sid}/items", a.withAuth(a.listDeploymentStageItems))
	mux.HandleFunc("POST /v1/deploymentPipelines/{pid}/stages/{sid}/assignWorkspace", a.withAuth(a.assignStageWorkspace))
	mux.HandleFunc("POST /v1/deploymentPipelines/{pid}/stages/{sid}/unassignWorkspace", a.withAuth(a.unassignStageWorkspace))
	mux.HandleFunc("POST /v1/deploymentPipelines/{pid}/deploy", a.withAuth(a.deployStageContent))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/operations", a.withAuth(a.listDeploymentOperations))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/operations/{oid}", a.withAuth(a.getDeploymentOperation))
	mux.HandleFunc("GET /v1/deploymentPipelines/{pid}/roleAssignments", a.withAuth(a.listDeploymentPipelineRoles))
	mux.HandleFunc("POST /v1/deploymentPipelines/{pid}/roleAssignments", a.withAuth(a.addDeploymentPipelineRole))
	mux.HandleFunc("DELETE /v1/deploymentPipelines/{pid}/roleAssignments/{prid}", a.withAuth(a.deleteDeploymentPipelineRole))

	a.registerSchedules(mux)
	a.registerTriggers(mux)
	a.registerMLV(mux)
	a.registerTyped(mux)
	a.registerAdminDomains(mux)
	a.registerActivityEvents(mux)
	a.registerGlobalService(mux)
	a.registerLabels(mux)
	a.registerTenantSettings(mux)
	a.registerAdminWorkspaces(mux)
	a.registerAdminItems(mux)
	a.registerCapacityOverrides(mux)
	a.registerLivy(mux)
	a.registerShortcuts(mux)
	a.registerExecuteQueries(mux)
	a.registerXMLA(mux)
	a.registerDatasets(mux)
	a.registerItemAccess(mux)
	a.registerRefreshes(mux)
	a.registerDatasources(mux)
	a.registerScanner(mux)
	a.registerVSCodeCompatibility(mux)
	a.registerAirflow(mux)
	a.registerMLflow(mux)
	a.registerKQL(mux)
	a.registerEventstream(mux)
	a.registerCatalog(mux)
	a.registerMCP(mux)

	mux.HandleFunc("GET /v1/operations/{oid}", a.withAuth(a.getOperation))
	mux.HandleFunc("GET /v1/operations/{oid}/result", a.withAuth(a.getOperationResult))
}

// ---- wire shapes ----

// fabricError is the control plane's error envelope.
type fabricError struct {
	ErrorCode string `json:"errorCode"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
	// IsRetriable is omitted unless the surface has been MEASURED to send it.
	// ErrorResponse documents the field, but emitting `false` everywhere would
	// assert something about surfaces nobody has checked — and a client reading
	// an unmeasured `false` would stop retrying something Fabric says to retry.
	IsRetriable *bool `json:"isRetriable,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	// Real Fabric echoes the error code in a header as well as the body;
	// documented client code branches on it (fabric-docs
	// real-time-intelligence/map/tutorial-create-real-time-map-python.md).
	w.Header().Set("x-ms-public-api-error-code", code)
	writeJSON(w, status, fabricError{ErrorCode: code, Message: msg, RequestID: store.NewID()})
}

// writeRetriableErr is writeErr for a refusal a tenant marks `isRetriable`.
// Used only where that flag has been observed on a real tenant.
func writeRetriableErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("x-ms-public-api-error-code", code)
	retriable := true
	writeJSON(w, status, fabricError{
		ErrorCode: code, Message: msg, RequestID: store.NewID(), IsRetriable: &retriable})
}

// ---- auth + RBAC plumbing ----

type handler func(w http.ResponseWriter, r *http.Request, p *auth.Principal)

// withAuth validates the bearer token and applies global fault switches.
func (a *API) withAuth(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		if a.rejectAll > 0 {
			a.rejectAll--
			a.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, "InternalError", "Injected fault.")
			return
		}
		a.mu.Unlock()
		if a.Auth == nil {
			// Symmetric with withPBIAuth. Without this the nil validator is a
			// method call on nil, which panics: net/http closes the socket and
			// the client sees EOF with nothing naming the cause. A 501 that
			// says "not configured" is the same information, delivered.
			writeErr(w, http.StatusNotImplemented, "AuthNotConfigured",
				"This emulator has no token validator configured.")
			return
		}
		p, err := a.Auth.ValidateRequest(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer authorization_uri="`+a.Auth.Issuer+`"`)
			writeErr(w, http.StatusUnauthorized, "TokenInvalid", err.Error())
			return
		}
		h(w, r, p)
	}
}

// requireRole loads the workspace and the caller's role on it, enforcing a
// minimum. It 404s unknown workspaces and 403s principals with no grant —
// Fabric hides workspaces the caller cannot see, but our single-tenant
// emulator favors debuggability. The fetched workspace is returned so
// handlers don't query it twice.
func (a *API) requireRole(w http.ResponseWriter, wid string, p *auth.Principal, min string) (ws *store.Workspace, role string, ok bool) {
	ws, err := a.Store.GetWorkspace(wid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "WorkspaceNotFound", "The workspace is not available.")
		return nil, "", false
	}
	role, err = a.Store.RoleOf(wid, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return nil, "", false
	}
	if role == "" || store.RoleRank(role) < store.RoleRank(min) {
		writeErr(w, http.StatusForbidden, "InsufficientPrivileges",
			fmt.Sprintf("The caller requires at least the %s role on the workspace.", min))
		return nil, "", false
	}
	return ws, role, true
}

// ---- fault control (wired to /_emulator/faults) ----

// SetFaults configures fault switches; negative values leave a field as-is.
func (a *API) SetFaults(failNext, rejectNext int, lroDelay int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if failNext >= 0 {
		a.failNext = failNext
	}
	if rejectNext >= 0 {
		a.rejectAll = rejectNext
	}
	a.lroDelay = lroDelay // -1 clears the override
}

// nextOpFate pops fault state for a new operation: its Running window and a
// forced failure code ("" = succeed).
func (a *API) nextOpFate() (delay int64, failWith string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delay = a.LRODelaySeconds
	if a.lroDelay >= 0 {
		delay = a.lroDelay
	}
	if a.failNext > 0 {
		a.failNext--
		failWith = "OperationFailed"
	}
	return delay, failWith
}

// startOperation records an LRO and writes the 202 envelope (both
// x-ms-operation-id — what documented scripts read — and Location).
func (a *API) startOperation(w http.ResponseWriter, r *http.Request, kind, resultRef string) {
	a.startOperationWithID(w, r, "", kind, resultRef)
}

// startOperationWithID is startOperation for callers that must know the
// operation id BEFORE the operation exists — a deployment records its
// per-item detail under that id so /operations/{id}/result can serve it.
// An empty id is generated as usual.
func (a *API) startOperationWithID(w http.ResponseWriter, r *http.Request, id, kind, resultRef string) {
	delay, failWith := a.nextOpFate()
	op := &store.Operation{ID: id, Kind: kind, ResultRef: resultRef, FailWith: failWith}
	op.CompleteAt = a.Store.Now() + delay
	a.acceptOperation(w, r, op)
}

// acceptOperation records op and writes its 202 envelope.
func (a *API) acceptOperation(w http.ResponseWriter, r *http.Request, op *store.Operation) {
	if err := a.Store.CreateOperation(op); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	loc := fmt.Sprintf("%s/v1/operations/%s", externalBase(r), op.ID)
	w.Header().Set("x-ms-operation-id", op.ID)
	w.Header().Set("Location", loc)
	w.Header().Set("Retry-After", fmt.Sprintf("%d", a.RetryAfterSeconds))
	w.WriteHeader(http.StatusAccepted)
}
