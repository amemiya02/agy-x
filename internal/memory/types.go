package memory

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Kind classifies a memory.
type Kind string

// Memory kinds. The set is closed: Remember and Stage reject anything else.
const (
	KindFix        Kind = "fix"        // an error and the change that fixed it
	KindPreference Kind = "preference" // how the user wants things done
	KindConvention Kind = "convention" // a project-wide rule
	KindCommand    Kind = "command"    // a known-good build/test/lint invocation
	KindFact       Kind = "fact"       // anything else worth remembering
	KindWarning    Kind = "warning"    // a pitfall to avoid
)

// Kinds lists every valid kind in display order.
var Kinds = []Kind{KindFix, KindPreference, KindConvention, KindCommand, KindFact, KindWarning}

// ParseKind validates a kind name (case-insensitive). The empty string means
// KindFact; any other unknown value is an ErrInvalidKind error.
func ParseKind(s string) (Kind, error) {
	n := strings.ToLower(strings.TrimSpace(s))
	if n == "" {
		return KindFact, nil
	}
	for _, k := range Kinds {
		if string(k) == n {
			return k, nil
		}
	}
	return "", fmt.Errorf("%w %q (want one of fix, preference, convention, command, fact, warning)", ErrInvalidKind, s)
}

// Status is the governance state of a memory.
type Status string

// Memory statuses.
const (
	StatusPending  Status = "pending"  // awaiting approval or corroboration; never injected
	StatusActive   Status = "active"   // injectable
	StatusPinned   Status = "pinned"   // user-vetted: injectable, never decayed, pruned, staled or auto-archived
	StatusStale    Status = "stale"    // its evidence vanished from the workspace; not injected
	StatusArchived Status = "archived" // retired; kept for history and restore
)

// Statuses lists every valid status.
var Statuses = []Status{StatusPending, StatusActive, StatusPinned, StatusStale, StatusArchived}

// ParseStatus validates a status name (case-insensitive).
func ParseStatus(s string) (Status, error) {
	n := strings.ToLower(strings.TrimSpace(s))
	for _, st := range Statuses {
		if string(st) == n {
			return st, nil
		}
	}
	return "", fmt.Errorf("%w %q", ErrInvalidStatus, s)
}

// Memory is one governed long-term memory.
type Memory struct {
	ID          int64
	Workspace   string // "" = global
	Kind        Kind
	Content     string
	ScopePath   string // workspace-relative dir/file it applies to ("" = whole workspace)
	Status      Status
	Utility     float64
	Hits        int
	Injections  int
	Evidence    Evidence
	StaleReason string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	LastUsedAt  *time.Time
}

// Evidence records where a memory came from. Files and Symbols drive the
// git-aware staleness check.
type Evidence struct {
	Conversation string   `json:"conversation,omitempty"`
	Steps        []int    `json:"steps,omitempty"`
	Files        []string `json:"files,omitempty"` // workspace-relative, slash-separated
	Symbols      []string `json:"symbols,omitempty"`
	Commands     []string `json:"commands,omitempty"`
	Source       string   `json:"source,omitempty"` // extractor id or "user"
}

// Candidate is a Stage-1 extraction result waiting in memory_staging.
type Candidate struct {
	Workspace, Kind, Content, ScopePath string
	Evidence                            Evidence
	Confidence                          float64
}

// GovernReport counts what one Govern run changed.
type GovernReport struct{ Promoted, Merged, Pruned, MarkedStale, Archived, Restored int }

// InjectQuery selects memories for one injection point.
type InjectQuery struct {
	ConversationID string
	Workspace      string   // absolute workspace root
	Cwd            string   // absolute; may lie outside Workspace (bound worktree)
	Query          string   // last user input
	Files          []string // workspace-relative slash paths (absolute paths inside Workspace are accepted)
}

// AuditEntry is one row of a memory's audit trail. Detail is a JSON object.
type AuditEntry struct {
	ID        int64
	MemoryID  int64
	Action    string
	Actor     string
	Detail    string
	CreatedAt time.Time
}

// InjectionKind is the injections.kind value Inject records. Deleting the
// rows of this kind for a conversation (e.g. after a host compaction) makes
// its memories injectable again.
const InjectionKind = "memory"

// Evidence sources (Evidence.Source).
const (
	SourceErrorFix   = "error-fix"         // failing command/tool → edits → same command succeeds
	SourceCorrection = "user-correction"   // user preference / correction wording
	SourceCommand    = "stable-command"    // successful build/test/lint invocation
	SourceRemember   = "x_memory_remember" // an x_memory_remember call seen in the transcript
	SourceUser       = "user"              // Service.Remember (explicit request)
)

// Act actions.
const (
	ActionApprove = "approve"
	ActionPin     = "pin"
	ActionUnpin   = "unpin"
	ActionArchive = "archive"
	ActionRestore = "restore"
	ActionDelete  = "delete"
	ActionEdit    = "edit"
)

// Audit actions written by the system in addition to the Act actions.
const (
	AuditPromote    = "promote"     // staging candidate became a new memory
	AuditRemember   = "remember"    // created or re-asserted by Service.Remember
	AuditMerge      = "merge"       // candidate merged into an existing memory
	AuditActivate   = "activate"    // pending memory auto-activated by corroboration
	AuditRevive     = "revive"      // system-archived memory re-learned from new evidence
	AuditPrune      = "prune"       // deleted for low utility
	AuditSuspect    = "suspect"     // evidence went missing (grace period starts)
	AuditEvidenceOK = "evidence_ok" // evidence came back before the memory went stale
	AuditStale      = "stale"       // evidence missing for stale_after
	AuditRestore    = "restore"     // evidence returned for a stale memory
)

// Tunables. They are part of the package contract so callers and tests can
// reason about the numbers.
const (
	// MaxContentBytes caps one memory's content.
	MaxContentBytes = 1024
	// DecayHalfLife is the utility half-life of memories that are not
	// reinforced or used.
	DecayHalfLife = 30 * 24 * time.Hour
	// MergeJaccard is the token Jaccard similarity at which a candidate is
	// merged into an existing memory of the same kind.
	MergeJaccard = 0.82
	// ActivationUtility is the utility at which a pending memory becomes
	// active without approval (when require_approval is off). Candidates with
	// confidence ≥ 0.6 start above it; weaker ones need corroboration.
	ActivationUtility = 0.55
	// RememberUtility is the starting utility of explicitly remembered facts.
	RememberUtility = 0.8
	// StagingRetention is how long processed staging rows are kept for
	// re-extraction dedupe.
	StagingRetention = 14 * 24 * time.Hour
)

// Errors.
var (
	ErrNotFound          = errors.New("memory: not found")
	ErrInvalidKind       = errors.New("memory: invalid kind")
	ErrInvalidStatus     = errors.New("memory: invalid status")
	ErrInvalidAction     = errors.New("memory: invalid action")
	ErrInvalidTransition = errors.New("memory: invalid transition")
	ErrEmptyContent      = errors.New("memory: empty content")
	ErrDuplicate         = errors.New("memory: duplicate content")
	ErrDisabled          = errors.New("memory: disabled by configuration")
)
