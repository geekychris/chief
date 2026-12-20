package methods

import (
	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/dispatch"
	"github.com/geekychris/chief/internal/project"
	"github.com/geekychris/chief/internal/store"
)

// ---------- dispatch.suggest ----------

// DispatchSuggestRequest asks chiefd to propose how a ticket should run in
// the cloud. Workflow overrides the [workflow:] tag (a catalog name or
// "interactive-session"); Endpoint overrides the project's endpoint.
type DispatchSuggestRequest struct {
	TaskID   string `json:"task_id"`
	Workflow string `json:"workflow,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

type DispatchSuggestResponse struct {
	Task        store.Task          `json:"task"`
	ProjectName string              `json:"project_name"`
	Endpoint    string              `json:"endpoint"`
	Branch      string              `json:"branch"`
	Recipe      project.CloudRecipe `json:"recipe"`
	Suggestion  dispatch.Suggestion `json:"suggestion"`
	// Plan is the suggestion converted into a ready-to-start plan; the
	// client may edit it and pass it back to dispatch.start.
	Plan dispatch.Plan `json:"plan"`
	// CatalogSize is how many workflows the endpoint offered.
	CatalogSize int `json:"catalog_size"`
	// Env is the environment the plan composes as-is (recipe + suggested
	// extras), flattened so a client can prefill an editor; send edits
	// back as plan.env.
	Env dispatch.Env `json:"env"`
}

// ---------- dispatch.catalog ----------

// DispatchCatalogRequest lists the workflows a ticket (or project) can be
// dispatched with. Endpoint overrides the project's endpoint; with neither
// TaskID nor Project the default endpoint is used.
type DispatchCatalogRequest struct {
	TaskID   string `json:"task_id,omitempty"`
	Project  string `json:"project,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// Tag narrows to one catalog tag ("" = every published workflow).
	Tag string `json:"tag,omitempty"`
}

// CatalogRow is one choice in the dispatch workflow picker. The built-in
// interactive-session mode is always the first row (Builtin=true).
type CatalogRow struct {
	Name           string                      `json:"name"`
	Version        string                      `json:"version,omitempty"`
	Title          string                      `json:"title,omitempty"`
	Summary        string                      `json:"summary,omitempty"`
	WhenToUse      string                      `json:"whenToUse,omitempty"`
	Interactive    bool                        `json:"interactive"`
	Tags           []string                    `json:"tags,omitempty"`
	Builtin        bool                        `json:"builtin,omitempty"`
	Parameters     []string                    `json:"parameters,omitempty"`
	ParameterSpec  map[string]cloudstack.Field `json:"parameterSpec,omitempty"`
	ParameterHints map[string]string           `json:"parameterHints,omitempty"`
	WorkspaceParam string                      `json:"workspaceParam,omitempty"`
}

type DispatchCatalogResponse struct {
	Endpoint string       `json:"endpoint"`
	Entries  []CatalogRow `json:"entries"`
}

// ---------- cloud.recipe_options ----------

// CloudRecipeOptionsRequest lists an endpoint's environment building
// blocks (base images, packs, bundles). Endpoint "" = the project's (when
// TaskID/Project is given) or the default endpoint.
type CloudRecipeOptionsRequest struct {
	Endpoint string `json:"endpoint,omitempty"`
	TaskID   string `json:"task_id,omitempty"`
	Project  string `json:"project,omitempty"`
}

// RecipeOption is one base image, pack or bundle.
type RecipeOption struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Requires: packs this pack depends on. Packs: what a bundle expands to.
	Requires      []string `json:"requires,omitempty"`
	Packs         []string `json:"packs,omitempty"`
	SuggestedBase string   `json:"suggestedBase,omitempty"`
	Extends       string   `json:"extends,omitempty"`
}

type CloudRecipeOptionsResponse struct {
	Endpoint string         `json:"endpoint"`
	Bases    []RecipeOption `json:"bases"`
	Packs    []RecipeOption `json:"packs"`
	Bundles  []RecipeOption `json:"bundles"`
	// Recipe is the project's saved cloud.recipe when a task/project was
	// given (handy to prefill an editor).
	Recipe *project.CloudRecipe `json:"recipe,omitempty"`
}

// ---------- cloud.sessions ----------

// CloudSessionsRequest lists every session of a dispatched ticket's
// workspace (claude, terminal, and workflow node sessions).
type CloudSessionsRequest struct {
	TaskID string `json:"task_id"`
}

// CloudSessionRow is one workspace session. Role is "claude" for the
// ticket's Claude session, "term" for its plain terminal, "" otherwise.
type CloudSessionRow struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	Role  string `json:"role,omitempty"`
}

type CloudSessionsResponse struct {
	Endpoint    string            `json:"endpoint"`
	WorkspaceID string            `json:"workspace_id"`
	Sessions    []CloudSessionRow `json:"sessions"`
}

// ---------- dispatch.start / list / cancel ----------

type DispatchStartRequest struct {
	Plan dispatch.Plan `json:"plan"`
	// SaveEnv writes plan.env to .chief/project.yaml cloud.recipe before
	// starting ("save as project default").
	SaveEnv bool `json:"save_env,omitempty"`
}

type DispatchStartResponse struct {
	Dispatch store.Dispatch `json:"dispatch"`
}

type DispatchListRequest struct {
	// All includes finished dispatches; default is open work only.
	All bool `json:"all,omitempty"`
	// ProjectID narrows to one project (id, name or path).
	ProjectID string `json:"project_id,omitempty"`
}

// BoardRow is one line of `chief board`: an open ticket, local or cloud.
type BoardRow struct {
	TaskID      string            `json:"task_id"`
	ProjectID   string            `json:"project_id"`
	ProjectName string            `json:"project_name"`
	Title       string            `json:"title"`
	Status      store.TaskStatus  `json:"status"`
	Priority    int               `json:"priority"`
	Where       string            `json:"where"` // "cloud" | "local" | "backlog"
	Stage       string            `json:"stage"`
	Lights      map[string]string `json:"lights"`
	Dispatch    *store.Dispatch   `json:"dispatch,omitempty"`
	// LocalSurface is the project's bound cmux surface (local work).
	LocalSurface string `json:"local_surface,omitempty"`
}

type DispatchListResponse struct {
	Rows []BoardRow `json:"rows"`
}

type DispatchCancelRequest struct {
	TaskID  string `json:"task_id"`
	Archive bool   `json:"archive,omitempty"` // archive instead of suspend
}

type DispatchCancelResponse struct {
	Dispatch store.Dispatch `json:"dispatch"`
}

// ---------- cloud.session / cloud.open / cloud.send ----------

// CloudSessionRequest resolves (and for Term, creates on first use) the
// session to attach to for a dispatched ticket.
type CloudSessionRequest struct {
	TaskID string `json:"task_id"`
	Term   bool   `json:"term,omitempty"`
	// SessionID picks any other session of the ticket's workspace (e.g. a
	// workflow's plan/review node session); it must belong to the
	// dispatch's workspace. Overrides Term.
	SessionID string `json:"session_id,omitempty"`
}

type CloudSessionResponse struct {
	Endpoint    string `json:"endpoint"`
	WorkspaceID string `json:"workspace_id"`
	SessionID   string `json:"session_id"`
	State       string `json:"state,omitempty"`
	Name        string `json:"name,omitempty"`
	Kind        string `json:"kind,omitempty"`
}

// CloudOpenRequest opens a new cmux surface running `chief attach`.
type CloudOpenRequest struct {
	TaskID string `json:"task_id"`
	Term   bool   `json:"term,omitempty"`
}

type CloudOpenResponse struct {
	Command      string `json:"command"`
	SurfaceRef   string `json:"surface_ref,omitempty"`
	WorkspaceRef string `json:"workspace_ref,omitempty"`
	SessionID    string `json:"session_id"`
	NewWorkspace bool   `json:"new_workspace,omitempty"`
}

// CloudSendRequest types text into a dispatched ticket's claude (or
// terminal) session and presses Enter.
type CloudSendRequest struct {
	TaskID string `json:"task_id"`
	Text   string `json:"text"`
	Term   bool   `json:"term,omitempty"`
}

type CloudSendResponse struct {
	SessionID string `json:"session_id"`
}

// ---------- cloud.setup / cloud.endpoints ----------

// CloudSetupRequest proposes (Save=false) or saves (Save=true) a
// project's cloud configuration. On save, Recipe is the approved recipe
// (nil keeps the proposal).
type CloudSetupRequest struct {
	Project   string               `json:"project"`
	Endpoint  string               `json:"endpoint,omitempty"`
	ProjectID string               `json:"cs_project_id,omitempty"`
	RepoURL   string               `json:"repo_url,omitempty"`
	Branch    string               `json:"base_branch,omitempty"`
	Save      bool                 `json:"save,omitempty"`
	Recipe    *project.CloudRecipe `json:"recipe,omitempty"`
	// DefaultWorkflow is written as cloud.default_workflow on save.
	DefaultWorkflow string `json:"default_workflow,omitempty"`
}

type CloudSetupResponse struct {
	Proposal dispatch.RecipeProposal `json:"proposal"`
	Cloud    project.CloudCfg        `json:"cloud"`
	Saved    bool                    `json:"saved"`
}

type CloudEndpoint struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Default  bool   `json:"default"`
	HasToken bool   `json:"has_token"`
	Error    string `json:"error,omitempty"`
}

type CloudEndpointsResponse struct {
	Endpoints []CloudEndpoint `json:"endpoints"`
}

// CloudCredentialsRequest asks chiefd for one endpoint's URL + bearer
// token. It exists so `chief attach`, run by cmux in a shell that has
// neither the token env var nor Keychain access, can still connect: the
// socket is 0600, so only the user who owns chiefd can ask.
type CloudCredentialsRequest struct {
	Endpoint string `json:"endpoint"`
}

type CloudCredentialsResponse struct {
	Endpoint string `json:"endpoint"`
	URL      string `json:"url"`
	Token    string `json:"token"`
}

// ---------- gates ----------

// GateRow is an open workflow human task for a dispatched ticket.
type GateRow struct {
	Endpoint    string               `json:"endpoint"`
	TaskID      string               `json:"task_id,omitempty"`
	Title       string               `json:"title,omitempty"`
	ProjectName string               `json:"project_name,omitempty"`
	HumanTask   cloudstack.HumanTask `json:"human_task"`
}

type GatesListRequest struct {
	// All includes human tasks of runs chief did not dispatch.
	All bool `json:"all,omitempty"`
}

type GatesListResponse struct {
	Gates  []GateRow `json:"gates"`
	Errors []string  `json:"errors,omitempty"`
}

type GatesRespondRequest struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint,omitempty"`
	Decision string `json:"decision"` // approve | reject
	Comment  string `json:"comment,omitempty"`
}

type GatesRespondResponse struct {
	HumanTask cloudstack.HumanTask `json:"human_task"`
}
