package buildtarget

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type State string

const (
	StateRunning     State = "running"
	StateSucceeded   State = "succeeded"
	StateFailed      State = "failed"
	StateInterrupted State = "interrupted"
)

func (s State) Terminal() bool {
	return s == StateSucceeded || s == StateFailed || s == StateInterrupted
}

func (s State) Valid() bool {
	return s == StateRunning || s.Terminal()
}

type Stage string

const (
	StageFetching        Stage = "fetching"
	StageBuilding        Stage = "building"
	StageStoringArtifact Stage = "storing_artifact"
	StageFinished        Stage = "finished"
)

func (s Stage) Valid() bool {
	switch s {
	case StageFetching, StageBuilding, StageStoringArtifact, StageFinished:
		return true
	default:
		return false
	}
}

const (
	ErrorInvalidArgument     = "invalid_argument"
	ErrorInvalidTarget       = "invalid_target"
	ErrorBuildBusy           = "build_busy"
	ErrorJobNotFound         = "job_not_found"
	ErrorArtifactNotReady    = "artifact_not_ready"
	ErrorBuildFailed         = "build_failed"
	ErrorPrerequisiteMissing = "prerequisite_missing"
	ErrorInternal            = "internal"
)

type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Artifact struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

type Job struct {
	Version        int        `json:"version"`
	JobID          string     `json:"job_id"`
	TargetID       string     `json:"target_id"`
	PluginID       string     `json:"plugin_id"`
	RequestedRef   string     `json:"requested_ref"`
	ResolvedCommit string     `json:"resolved_commit,omitempty"`
	State          State      `json:"state"`
	Stage          Stage      `json:"stage"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	Error          *JobError  `json:"error,omitempty"`
	Artifact       *Artifact  `json:"artifact,omitempty"`
}

type EvidenceRef struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

const (
	EvidenceKindJobRecord = "job_record"
	EvidenceKindLog       = "log"
	EvidenceKindArtifact  = "artifact"
	ListIssueCorruptJob   = "corrupt_job_record"
)

type ListIssue struct {
	Code  string `json:"code"`
	JobID string `json:"job_id,omitempty"`
	Path  string `json:"path,omitempty"`
}

type JobListEntry struct {
	Job          Job
	EvidenceRefs []EvidenceRef
}

type JobListSnapshot struct {
	Items  []JobListEntry
	Issues []ListIssue
}

type ListRequest struct {
	States   []State
	TargetID string
	Limit    int
}

type ListResult struct {
	Items   []JobListEntry
	HasMore bool
	Issues  []ListIssue
}

type SourceConfig struct {
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	Ref      string `json:"ref"`
	TokenEnv string `json:"token_env,omitempty"`
	Username string `json:"username,omitempty"`
}

type Target struct {
	ID       string          `json:"id"`
	Plugin   string          `json:"plugin"`
	Source   SourceConfig    `json:"source"`
	Settings json.RawMessage `json:"settings"`
}

type BuildRequest struct {
	TargetID  string
	Workspace string
	SourceRef string
	CommitSHA string
	Settings  json.RawMessage
	Log       io.Writer
	Env       []string
}

type ArtifactCandidate struct {
	Path        string
	FileName    string
	ContentType string
}

type Plugin interface {
	ID() string
	Validate(settings json.RawMessage) error
	Build(ctx context.Context, req BuildRequest) (ArtifactCandidate, error)
}

type PluginResolver interface {
	Resolve(id string) (Plugin, error)
}

type PrerequisiteChecker interface {
	CheckPrerequisites(ctx context.Context) error
}

type CodedError interface {
	error
	ErrorCode() string
}

type BuildError struct {
	Code    string
	Message string
	Cause   error
}

func (e *BuildError) Error() string {
	return e.Message
}

func (e *BuildError) Unwrap() error {
	return e.Cause
}

func (e *BuildError) ErrorCode() string {
	return e.Code
}

var ErrPluginNotFound = errors.New("plugin not registered")
