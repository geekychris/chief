package cloudstack

import (
	"encoding/json"
	"time"
)

// The types below mirror the subset of cloud_stack's wire shapes chief
// reads. Unknown fields are ignored on decode, so cloud_stack can grow
// its payloads without breaking chief. Field names follow cloud_stack's
// camelCase JSON (internal/domain, internal/workflow).

// ---------- workflow catalog ----------

// CatalogMeta is the digest-excluded `catalog` block on a workflow
// definition (CONTRACT §1).
type CatalogMeta struct {
	Title                string            `json:"title,omitempty"`
	Summary              string            `json:"summary,omitempty"`
	WhenToUse            string            `json:"whenToUse,omitempty"`
	Interactive          bool              `json:"interactive,omitempty"`
	Tags                 []string          `json:"tags,omitempty"`
	WorkspaceParam       string            `json:"workspaceParam,omitempty"`
	RequiredCapabilities []string          `json:"requiredCapabilities,omitempty"`
	ParameterHints       map[string]string `json:"parameterHints,omitempty"`
}

// Field mirrors portschema.Field — the declared shape of one run parameter.
type Field struct {
	Type        string           `json:"type"`
	Description string           `json:"description,omitempty"`
	Optional    bool             `json:"optional,omitempty"`
	Enum        []string         `json:"enum,omitempty"`
	Fields      map[string]Field `json:"fields,omitempty"`
	Items       *Field           `json:"items,omitempty"`
}

// CatalogEntry is one item of GET /v1/workflow-catalog: the latest
// published version of a definition plus its launch metadata.
type CatalogEntry struct {
	Name          string           `json:"name"`
	Version       string           `json:"version"`
	Digest        string           `json:"digest"`
	Catalog       *CatalogMeta     `json:"catalog,omitempty"`
	Parameters    []string         `json:"parameters,omitempty"`
	ParameterSpec map[string]Field `json:"parameterSpec,omitempty"`
}

// HasTag reports whether the entry's catalog block carries tag.
func (e CatalogEntry) HasTag(tag string) bool {
	if e.Catalog == nil {
		return false
	}
	for _, t := range e.Catalog.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// definition is the fallback shape from GET /v1/workflows when the
// catalog route is not deployed yet.
type definition struct {
	Name          string           `json:"name"`
	Version       string           `json:"version"`
	Digest        string           `json:"digest"`
	Parameters    []string         `json:"parameters,omitempty"`
	ParameterSpec map[string]Field `json:"parameterSpec,omitempty"`
	Catalog       *CatalogMeta     `json:"catalog,omitempty"`
	State         string           `json:"state"`
	CreatedAt     time.Time        `json:"createdAt"`
}

// ---------- recipes ----------

// Manifest is the Workspace recipe manifest accepted by
// POST /v1/recipes:resolve and :from-recipe (composer.Manifest).
type Manifest struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   ManifestMeta `json:"metadata"`
	Spec       ManifestSpec `json:"spec"`
	// Labels is duplicated at the top level as well as metadata.labels so
	// whichever placement cloud_stack settles on (CONTRACT §2) picks it up.
	// Unknown fields are ignored by cloud_stack's decoder.
	Labels map[string]string `json:"labels,omitempty"`
}

type ManifestMeta struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type ManifestSpec struct {
	Project      string               `json:"project,omitempty"`
	Repositories []ManifestRepository `json:"repositories,omitempty"`
	Environment  ManifestEnvironment  `json:"environment"`
	Credentials  []string             `json:"credentials,omitempty"`
	Env          map[string]string    `json:"env,omitempty"`
}

type ManifestRepository struct {
	URL  string `json:"url,omitempty"`
	Ref  string `json:"ref"`
	Path string `json:"path,omitempty"`
}

// ManifestEnvironment: Capabilities holds pack names AND bundle names —
// cloud_stack's resolver expands bundles into packs.
type ManifestEnvironment struct {
	Base         string   `json:"base"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// ManifestAPIVersion / ManifestKind are the values cloud_stack's
// recipes/schema expects.
const (
	ManifestAPIVersion = "workspace.geekychris.dev/v1alpha1"
	ManifestKind       = "Workspace"
)

// DetectResult is POST /v1/recipes:detect-devcontainer's reply.
type DetectResult struct {
	Detected bool            `json:"detected"`
	Reason   string          `json:"reason,omitempty"`
	Manifest *Manifest       `json:"manifest,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
	Source   json.RawMessage `json:"source,omitempty"`
}

// CatalogItem is one base image / pack / bundle from the recipes listing
// routes. Only metadata is decoded; specs stay raw.
type CatalogItem struct {
	Metadata struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec,omitempty"`
}

// ---------- workspaces / runtimes ----------

type Workspace struct {
	ID        string            `json:"id"`
	ProjectID string            `json:"projectId"`
	Name      string            `json:"name"`
	Slug      string            `json:"slug"`
	State     string            `json:"state"`
	Labels    map[string]string `json:"labels,omitempty"`
	Spec      struct {
		Labels map[string]string `json:"labels,omitempty"`
	} `json:"spec"`
	ArchivedAt *time.Time `json:"archivedAt,omitempty"`
}

// Workspace states (domain.WorkspaceState).
const (
	WorkspaceCreating     = "CREATING"
	WorkspaceProvisioning = "PROVISIONING"
	WorkspaceStarting     = "STARTING"
	WorkspaceReady        = "READY"
	WorkspaceSuspended    = "SUSPENDED"
	WorkspaceStopped      = "STOPPED"
	WorkspaceError        = "ERROR"
	WorkspaceDeleted      = "DELETED"
)

type Runtime struct {
	ID           string `json:"id"`
	WorkspaceID  string `json:"workspaceId"`
	State        string `json:"state"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// CreateWorkspaceResult is the :from-recipe 201 body.
type CreateWorkspaceResult struct {
	Workspace Workspace `json:"workspace"`
	Runtime   Runtime   `json:"runtime"`
}

// ---------- sessions ----------

type Session struct {
	ID           string   `json:"id"`
	WorkspaceID  string   `json:"workspaceId"`
	RuntimeID    string   `json:"runtimeId,omitempty"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Command      []string `json:"command,omitempty"`
	State        string   `json:"state"`
	Prompts      []string `json:"prompts,omitempty"`
	PromptCursor int      `json:"promptCursor"`
}

// Session states. awaiting_login / auth_failed come from CONTRACT §4.
const (
	SessionPending       = "pending"
	SessionReady         = "ready"
	SessionRunning       = "running"
	SessionWaitingInput  = "waiting_for_input"
	SessionCompleted     = "completed"
	SessionFailed        = "failed"
	SessionAwaitingLogin = "awaiting_login"
	SessionAuthFailed    = "auth_failed"
)

// SessionKind values (domain.SessionKind). The claude CLI is kind
// "agent" (cloud_stack's default command for it is ["claude"]).
const (
	SessionKindAgent = "agent"
	SessionKindShell = "shell"
)

// LiveSession is the supervisor's live overlay (supervisorclient.SessionInfo).
type LiveSession struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	BytesOut int64  `json:"bytesOut"`
	Attached int    `json:"attached"`
}

// SessionView is GET /v1/sessions/{id} and the POST create reply.
type SessionView struct {
	Session Session      `json:"session"`
	Live    *LiveSession `json:"live,omitempty"`
}

// State returns the most specific state known: the durable row's state
// wins when it is one of the contract's auth states, else the live view.
func (v SessionView) State() string {
	switch v.Session.State {
	case SessionAwaitingLogin, SessionAuthFailed:
		return v.Session.State
	}
	if v.Live != nil && v.Live.State != "" {
		return v.Live.State
	}
	return v.Session.State
}

type CreateSessionRequest struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind"`
	Command []string `json:"command,omitempty"`
	Prompts []string `json:"prompts,omitempty"`
	Gate    string   `json:"gate,omitempty"`
}

// ---------- workflow runs ----------

type StartRunRequest struct {
	Name       string            `json:"name,omitempty"`
	Version    string            `json:"version,omitempty"`
	Digest     string            `json:"digest,omitempty"`
	Parameters map[string]any    `json:"parameters,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

type Run struct {
	ID               string          `json:"id"`
	DefinitionDigest string          `json:"definitionDigest"`
	DefinitionName   string          `json:"definitionName"`
	Parameters       json.RawMessage `json:"parameters,omitempty"`
	State            string          `json:"state"`
	Error            string          `json:"error,omitempty"`
}

// Run states (workflow.RunState).
const (
	RunCreated   = "created"
	RunRunning   = "running"
	RunWaiting   = "waiting"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	RunCancelled = "cancelled"
)

type NodeInstance struct {
	ID        string `json:"id"`
	Logical   string `json:"logicalId"`
	Kind      string `json:"kind"`
	Iteration int    `json:"iteration"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
}

// RunSnapshot is GET /v1/workflow-runs/{id}.
type RunSnapshot struct {
	Run        Run            `json:"run"`
	Nodes      []NodeInstance `json:"nodes"`
	HumanTasks []HumanTask    `json:"humanTasks"`
}

type RunEvent struct {
	RunID          string          `json:"runId"`
	Sequence       int             `json:"sequence"`
	Type           string          `json:"type"`
	NodeInstanceID string          `json:"nodeInstanceId,omitempty"`
	At             time.Time       `json:"at"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

type HumanTask struct {
	ID               string          `json:"id"`
	RunID            string          `json:"runId"`
	NodeInstanceID   string          `json:"nodeInstanceId"`
	Kind             string          `json:"kind,omitempty"`
	SessionID        string          `json:"sessionId,omitempty"`
	Question         string          `json:"question"`
	ApproveField     string          `json:"approveField"`
	State            string          `json:"state"`
	ExpectedRevision int             `json:"expectedRevision"`
	Response         json.RawMessage `json:"response,omitempty"`
	CreatedAt        time.Time       `json:"createdAt"`
}
