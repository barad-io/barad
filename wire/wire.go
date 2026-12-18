// Package wire is the part of the Barad API's JSON that this command line
// reads and writes: the fields it uses, with the server's names. The server
// keeps a test that each of these is a subset of its own types, so a change
// on the server that would break the command line fails there first.
package wire

import (
	"encoding/json"
	"time"
)

type (
	Provider        string // claude, openai, codex, xai, grok, antigravity
	ReasoningEffort string
	MachineStatus   string
	TurnStatus      string
	TurnOrigin      string
	ItemKind        string
	EventKind       string
)

const (
	RuntimeVersionV2 = 2

	MachineStatusDehydrated  MachineStatus = "dehydrated"
	MachineStatusHydrating   MachineStatus = "hydrating"
	MachineStatusHydrated    MachineStatus = "hydrated"
	MachineStatusDehydrating MachineStatus = "dehydrating"
	MachineStatusBroken      MachineStatus = "broken"
	MachineStatusDeleting    MachineStatus = "deleting"
	MachineStatusArchiving   MachineStatus = "archiving"
	MachineStatusArchived    MachineStatus = "archived"

	TurnStatusActive     TurnStatus = "active"
	TurnStatusCompacting TurnStatus = "compacting"
	TurnStatusCompleted  TurnStatus = "completed"
	TurnStatusFailed     TurnStatus = "failed"
	TurnStatusCancelled  TurnStatus = "cancelled"

	TurnOriginUser       TurnOrigin = "user"
	TurnOriginAutonomous TurnOrigin = "autonomous"

	DeliveryModeSteer = "steer"
	DeliveryModeQueue = "queue"

	ItemKindUser              ItemKind = "user"
	ItemKindAssistant         ItemKind = "assistant"
	ItemKindReasoning         ItemKind = "reasoning"
	ItemKindToolCall          ItemKind = "tool_call"
	ItemKindToolResult        ItemKind = "tool_result"
	ItemKindContextCompaction ItemKind = "context_compaction"
	ItemKindProviderOutput    ItemKind = "provider_output"

	EventKindModelDelta EventKind = "model_delta"
	EventKindStatus     EventKind = "status"

	// CommandKindNewSession is the tool call that proposes a new session.
	CommandKindNewSession = "new_session"

	DefaultProjectID   = "default"
	DefaultProjectName = "Default"
)

// ProjectColours are the colours a project can have: palette names, which
// the web app draws in each theme. Default's own, slate, is not among them.
var ProjectColours = []string{"coral", "amber", "lime", "teal", "sky", "indigo", "violet", "rose"}

// The API's limits on a message and what goes with it.
const (
	PromptMediaMaximumItems      = 10
	PromptMediaMaximumBytes      = 20 << 20
	PromptMediaMaximumTotalBytes = 50 << 20
	PromptTextMaximumBytes       = 1 << 20
	MessageTextMaximumBytes      = 64 << 10
	PromptTextType               = "text/plain"
)

type TokenUsage struct {
	InputTokens   int `json:"input_tokens"`
	OutputTokens  int `json:"output_tokens"`
	ContextTokens int `json:"context_tokens,omitempty"`
}

type Session struct {
	SessionID             string          `json:"session_id"`
	Name                  string          `json:"name,omitempty"`
	ProviderResourceID    string          `json:"provider_resource_id"`
	Provider              Provider        `json:"provider"`
	Agent                 string          `json:"agent,omitempty"`
	RuntimeVersion        int             `json:"runtime_version,omitempty"`
	Size                  string          `json:"size,omitempty"`
	AgentAuthenticated    *bool           `json:"agent_authenticated,omitempty"`
	AgentAuthMethod       string          `json:"agent_auth_method,omitempty"`
	SupportsSteering      bool            `json:"supports_steering,omitempty"`
	ActiveBackgroundTasks int             `json:"active_background_tasks,omitempty"`
	BackgroundTasks       []string        `json:"background_tasks,omitempty"`
	LegacySourceID        string          `json:"legacy_source_id,omitempty"`
	Model                 string          `json:"model"`
	ReasoningEffort       ReasoningEffort `json:"reasoning_effort,omitempty"`
	FastMode              bool            `json:"fast_mode"`
	MachineStatus         MachineStatus   `json:"machine_status"`
	HydrationEpoch        int64           `json:"hydration_epoch,omitempty"`
	// When an idle awake computer sleeps: ten minutes after its last activity. A turn or a
	// running command keeps it awake.
	DehydrateAfter            time.Time         `json:"dehydrate_after,omitzero"`
	ActiveCommandCount        int               `json:"active_command_count,omitempty"`
	PendingTurn               bool              `json:"pending_turn,omitempty"`
	CurrentTurnID             string            `json:"current_turn_id,omitempty"`
	LatestTerminalTurnID      string            `json:"latest_terminal_turn_id,omitempty"`
	LatestTerminalTurnStatus  TurnStatus        `json:"latest_terminal_turn_status,omitempty"`
	LatestTerminalTurnAt      time.Time         `json:"latest_terminal_turn_at,omitzero"`
	LatestUserPromptAt        time.Time         `json:"latest_user_prompt_at,omitzero"`
	ContextWindowTokens       int               `json:"context_window_tokens"`
	SupportsReasoningEffort   bool              `json:"supports_reasoning_effort,omitempty"`
	SupportedReasoningEfforts []ReasoningEffort `json:"supported_reasoning_efforts,omitempty"`
	AutoCompactTokenLimit     int               `json:"auto_compact_token_limit"`
	LatestProviderUsage       TokenUsage        `json:"latest_provider_usage"`
	ProjectID                 string            `json:"project_id"`
	ArchivedAt                time.Time         `json:"archived_at,omitzero"`
	Origin                    *SessionOrigin    `json:"origin,omitempty"`
	CreatedAt                 time.Time         `json:"created_at"`
	UpdatedAt                 time.Time         `json:"updated_at"`
}

// IsV2 reports whether this session runs on the Barad v2 native harness runtime.
func (s Session) IsV2() bool { return s.RuntimeVersion >= RuntimeVersionV2 }

// AuthRequired reports whether this v2 session is blocked on harness sign-in.
func (s Session) AuthRequired() bool {
	return s.IsV2() && s.AgentAuthenticated != nil && !*s.AgentAuthenticated
}

// HasBackgroundTasks reports whether this session is hydrated and currently
// running protocol-tracked background tasks/subagents.
func (s Session) HasBackgroundTasks() bool {
	return s.MachineStatus == MachineStatusHydrated && s.ActiveBackgroundTasks > 0
}

// NewerSession returns whichever snapshot of the same session is fresher by
// hydration epoch and UpdatedAt timestamp, preventing out-of-order /sessions
// and /sync responses from resurrecting stale status fields.
func NewerSession(prev, next Session) Session {
	if prev.SessionID == "" || prev.SessionID != next.SessionID {
		return next
	}
	if prev.HydrationEpoch != next.HydrationEpoch && (prev.HydrationEpoch > 0 || next.HydrationEpoch > 0) {
		if prev.HydrationEpoch > next.HydrationEpoch {
			return prev
		}
		return next
	}
	if !prev.UpdatedAt.IsZero() && !next.UpdatedAt.IsZero() && prev.UpdatedAt.After(next.UpdatedAt) {
		return prev
	}
	return next
}

// HarnessID returns the canonical v2 agent identifier (claude, codex, grok, agy, copilot, opencode, muse).
func (s Session) HarnessID() string {
	if s.Agent != "" {
		return s.Agent
	}
	switch s.Provider {
	case "claude":
		return "claude"
	case "openai", "codex":
		return "codex"
	case "xai", "grok":
		return "grok"
	case "antigravity":
		return "agy"
	case "github", "copilot":
		return "copilot"
	case "opencode":
		return "opencode"
	case "meta", "muse":
		return "muse"
	default:
		return string(s.Provider)
	}
}

// SessionOrigin is the proposal a session was started from.
type SessionOrigin struct {
	SessionID string `json:"session_id"`
	Sequence  int64  `json:"sequence"`
}

type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Turn struct {
	TurnID          string     `json:"turn_id"`
	Origin          TurnOrigin `json:"origin,omitempty"`
	Status          TurnStatus `json:"status"`
	CancelRequested bool       `json:"cancel_requested"`
	Failure         *ErrorInfo `json:"failure,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	CompletedAt     time.Time  `json:"completed_at,omitempty"`
}

type TranscriptItem struct {
	SessionID  string          `json:"session_id"`
	Sequence   int64           `json:"sequence"`
	TurnID     string          `json:"turn_id,omitempty"`
	StreamID   string          `json:"stream_id,omitempty"`
	Kind       ItemKind        `json:"kind"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	Streaming  bool            `json:"streaming,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

type Event struct {
	SessionID string          `json:"session_id"`
	TurnID    string          `json:"turn_id"`
	StreamID  string          `json:"stream_id"`
	Sequence  int64           `json:"sequence"`
	Kind      EventKind       `json:"kind"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

type UserPromptPayload struct {
	Text      string           `json:"text,omitempty"`
	RequestID string           `json:"request_id,omitempty"`
	Media     []PromptMediaRef `json:"media,omitempty"`
}

type PromptMediaRef struct {
	MediaID   string `json:"media_id"`
	Filename  string `json:"filename"`
	MediaType string `json:"media_type"`
}

type PromptMedia struct {
	MediaID string `json:"media_id"`
}

type PresignedHTTPRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
}

type SessionProposalRepository struct {
	Repository   string  `json:"repository"`
	RequestedRef *string `json:"requested_ref"`
}

type SessionProposalVariable struct {
	Name string `json:"name"`
}

type SessionProposal struct {
	Title        string                      `json:"title"`
	Reason       string                      `json:"reason"`
	Prompt       string                      `json:"prompt"`
	Repositories []SessionProposalRepository `json:"repositories"`
	Environment  []SessionProposalVariable   `json:"environment"`
}

type SessionProposalDecision struct {
	Sequence      int64     `json:"sequence"`
	Status        string    `json:"status"`
	DestinationID string    `json:"destination_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type SessionProposalView struct {
	Sequence int64                    `json:"sequence"`
	Proposal SessionProposal          `json:"proposal"`
	Decision *SessionProposalDecision `json:"decision,omitempty"`
}

type InboxMessage struct {
	RequestID    string           `json:"request_id"`
	Text         string           `json:"text"`
	DeliveryMode string           `json:"delivery_mode,omitempty"`
	Media        []PromptMediaRef `json:"media,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

type MessageAdmission struct {
	Session *Session      `json:"session"`
	Inbox   *InboxMessage `json:"inbox,omitempty"`
}

// SessionGitRepository is a repository a session's Git credentials reach.
type SessionGitRepository struct {
	GitSourceResourceID string `json:"git_source_resource_id"`
	Host                string `json:"host"`
	CanonicalPath       string `json:"canonical_path"`
}

// EnvironmentVariable is a variable agent commands and terminal shells
// receive. A secret's value is never sent back: it reads as empty.
type EnvironmentVariable struct {
	Name   string `json:"name"`
	Secret bool   `json:"secret"`
	Value  string `json:"value,omitempty"`
}

// EnvironmentView is a session's or a project's variables at a revision.
type EnvironmentView struct {
	Revision  int64                 `json:"revision"`
	Variables []EnvironmentVariable `json:"variables"`
}

// EnvironmentMutation sets and removes variables, if the environment is
// still at ExpectedRevision.
type EnvironmentMutation struct {
	ExpectedRevision int64                 `json:"expected_revision"`
	SetVariables     []EnvironmentVariable `json:"set_variables"`
	RemoveVariables  []string              `json:"remove_variables"`
}

// GitBranches are a repository's branches, and which is its default.
type GitBranches struct {
	DefaultBranch string   `json:"default_branch"`
	Branches      []string `json:"branches"`
}

// WorkspaceInstructionFile is an instruction file the agent read, and how
// much of it.
type WorkspaceInstructionFile struct {
	Path        string `json:"path"`
	LoadedBytes int    `json:"loaded_bytes"`
	SourceBytes int    `json:"source_bytes"`
}

// WorkspaceInstructions are the instruction files (AGENTS.md and the like)
// found when the workspace was set up.
type WorkspaceInstructions struct {
	ScannedAt            time.Time                  `json:"scanned_at,omitzero"`
	Loaded               []WorkspaceInstructionFile `json:"loaded"`
	Discovered           []string                   `json:"discovered"`
	DiscoveryTruncated   bool                       `json:"discovery_truncated"`
	ContentLimitBytes    int                        `json:"content_limit_bytes"`
	InstructionFileLimit int                        `json:"instruction_file_limit"`
}

type ProjectAgent struct {
	Agent              string          `json:"agent,omitempty"`
	ProviderResourceID string          `json:"provider_resource_id,omitempty"`
	Model              string          `json:"model"`
	ReasoningEffort    ReasoningEffort `json:"reasoning_effort,omitempty"`
	Size               string          `json:"size,omitempty"`
}

// AgentModelSpec describes one selectable model exposed by a harness driver.
type AgentModelSpec struct {
	ID                      string            `json:"id"`
	Label                   string            `json:"label"`
	SupportsReasoningEffort bool              `json:"supports_reasoning_effort,omitempty"`
	Efforts                 []ReasoningEffort `json:"efforts,omitempty"`
	DefaultEffort           ReasoningEffort   `json:"default_effort,omitempty"`
}

// AgentSpec describes a native Barad v2 harness returned by GET /agents.
type AgentSpec struct {
	ID           string           `json:"id"`
	Label        string           `json:"label"`
	Binary       string           `json:"binary"`
	APIKeyEnv    string           `json:"api_key_env"`
	LoginCommand string           `json:"login_command,omitempty"`
	DefaultModel string           `json:"default_model"`
	Models       []AgentModelSpec `json:"models"`
}

// MachineSize describes a selectable compute size returned by GET /agents.
type MachineSize struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Default bool   `json:"default,omitempty"`
}

// AgentsResponse is the payload returned by GET /agents.
type AgentsResponse struct {
	Agents []AgentSpec   `json:"agents"`
	Sizes  []MachineSize `json:"sizes"`
}

// ContinueSessionResponse is the payload returned by POST /sessions/{id}/continue.
type ContinueSessionResponse struct {
	Session       Session `json:"session"`
	HandoffPrompt string  `json:"handoff_prompt"`
}

type ProjectRepository struct {
	SourceID   string `json:"source_id"`
	Repository string `json:"repository"`
}

type Project struct {
	ProjectID    string              `json:"project_id"`
	Name         string              `json:"name"`
	Colour       string              `json:"colour"`
	Agent        *ProjectAgent       `json:"agent,omitempty"`
	Repositories []ProjectRepository `json:"repositories"`
	ClosingAt    time.Time           `json:"closing_at,omitzero"`
}

type ModelCapabilities struct {
	Model                   string            `json:"model"`
	SupportsReasoningEffort bool              `json:"supports_reasoning_effort"`
	ReasoningEfforts        []ReasoningEffort `json:"supported_reasoning_efforts"`
	DefaultReasoningEffort  ReasoningEffort   `json:"reasoning_effort"`
}

// AccountResource is a provider connection or a Git source.
type AccountResource struct {
	ResourceID     string `json:"resource_id"`
	Name           string `json:"name"`
	ProviderType   string `json:"provider_type,omitempty"`
	GitSourceType  string `json:"git_source_type,omitempty"`
	InstallationID int64  `json:"installation_id,omitempty"`
	AccountLogin   string `json:"account_login,omitempty"`
	AccountURL     string `json:"account_url,omitempty"`
	Deleting       bool   `json:"deleting,omitempty"`
}

// ProviderView is a provider connection as the API lists it.
type ProviderView struct {
	AccountResource
	Ready bool `json:"ready"`
}

// UpdatesProtocolVersion is the update socket's protocol.
const UpdatesProtocolVersion = 1

// DirtyMessage is the update socket's message: a hint, a ping or a pong.
type DirtyMessage struct {
	Type      string   `json:"type"`
	Version   int      `json:"version"`
	Sessions  []string `json:"sessions"`
	Summaries []string `json:"summaries"`
}

// Usage.

type CostMetrics struct {
	ProviderReportedNanodollars  int64 `json:"provider_reported_nanodollars"`
	CatalogCalculatedNanodollars int64 `json:"catalog_calculated_nanodollars"`
}

func (c CostMetrics) Nanodollars() int64 {
	return c.ProviderReportedNanodollars + c.CatalogCalculatedNanodollars
}

type UsageMetrics struct {
	InputTokens       int64       `json:"input_tokens"`
	CachedInputTokens int64       `json:"cached_input_tokens"`
	OutputTokens      int64       `json:"output_tokens"`
	ProcessedTokens   int64       `json:"processed_tokens"`
	ActualCost        CostMetrics `json:"actual_cost"`
	APIEquivalentCost CostMetrics `json:"api_equivalent_cost"`
}

// UsageBucket is one provider connection's or one model's usage.
type UsageBucket struct {
	ProviderResourceID   string       `json:"provider_resource_id,omitempty"`
	ProviderResourceName string       `json:"provider_resource_name,omitempty"`
	Provider             Provider     `json:"provider"`
	Model                string       `json:"model,omitempty"`
	Metrics              UsageMetrics `json:"metrics"`
}

type UsageDay struct {
	Date    string       `json:"date"`
	Metrics UsageMetrics `json:"metrics"`
}

// UsageReport is the account's provider usage by local day.
type UsageReport struct {
	Totals    UsageMetrics  `json:"totals"`
	Daily     []UsageDay    `json:"daily"`
	Providers []UsageBucket `json:"providers"`
	Models    []UsageBucket `json:"models"`
}

// WorkspaceTime is computer time and its charge.
type WorkspaceTime struct {
	BilledMinutes   int64 `json:"billed_minutes"`
	ChargedUSDNanos int64 `json:"charged_usd_nanos"`
	Runs            int64 `json:"runs"`
}

type WorkspaceDay struct {
	Date string `json:"date"`
	WorkspaceTime
}

// WorkspaceRun is one session's computer time in a report.
type WorkspaceRun struct {
	SessionID       string    `json:"session_id"`
	BilledMinutes   int64     `json:"billed_minutes"`
	ChargedUSDNanos int64     `json:"charged_usd_nanos"`
	Runs            int64     `json:"runs"`
	LastUsedAt      time.Time `json:"last_used_at"`
}

// WorkspaceUsage is the account's computer time by local day and by
// session, and what came into and went out of the balance.
type WorkspaceUsage struct {
	Totals          WorkspaceTime  `json:"totals"`
	Daily           []WorkspaceDay `json:"daily"`
	Workspaces      []WorkspaceRun `json:"workspaces"`
	BalanceActivity []BillingEntry `json:"balance_activity"`
}

// Signing in: the command line's device-code flow.

// CLISignInStarted is a new sign-in: the code you approve at VerificationURL,
// and the secret barad polls with.
type CLISignInStarted struct {
	UserCode        string `json:"user_code"`
	DeviceCode      string `json:"device_code"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	VerificationURL string `json:"verification_url"`
}

// CLITokens is an approved sign-in: a Cognito session on the command line's
// app client, and where to refresh and revoke it.
type CLITokens struct {
	AccessToken  string `json:"access_token"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	ClientID     string `json:"client_id"`
	CognitoURL   string `json:"cognito_url"`
}
