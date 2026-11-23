package buildtarget

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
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
	ErrorIdempotencyConflict = "idempotency_conflict"
	ErrorBuildBusy           = "build_busy"
	ErrorJobNotFound         = "job_not_found"
	ErrorLogNotReady         = "log_not_ready"
	ErrorInvalidLogOffset    = "invalid_log_offset"
	ErrorArtifactNotReady    = "artifact_not_ready"
	ErrorBuildFailed         = "build_failed"
	ErrorPrerequisiteMissing = "prerequisite_missing"
	ErrorInternal            = "internal"
)

const (
	DefaultLogLimitBytes = 64 * 1024
	MaxLogLimitBytes     = 256 * 1024
)

var (
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	jobIDPattern     = regexp.MustCompile(`^job-[A-Za-z0-9-]+$`)
)

var (
	ErrLogNotReady      = errors.New("build log is not ready")
	ErrInvalidLogOffset = errors.New("invalid build log offset")
)

type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Artifact struct {
	ProducerService string `json:"producer_service"`
	ProducerJobID   string `json:"producer_job_id"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	SizeBytes       int64  `json:"size_bytes"`
	SHA256          string `json:"sha256"`
	ContentType     string `json:"content_type"`
}

type StartRequest struct {
	TargetID  string  `json:"target_id"`
	Ref       string  `json:"ref"`
	RequestID *string `json:"request_id,omitempty"`
}

type StartInput struct {
	TargetID string `json:"target_id"`
	Ref      string `json:"ref"`
}

type LogChunk struct {
	Text      string `json:"text"`
	NextAfter int64  `json:"next_after"`
	EOF       bool   `json:"eof"`
	Truncated bool   `json:"truncated"`
}

type Job struct {
	Version        int         `json:"version"`
	JobID          string      `json:"job_id"`
	TargetID       string      `json:"target_id"`
	PluginID       string      `json:"plugin_id"`
	RequestedRef   string      `json:"requested_ref"`
	RequestID      string      `json:"request_id,omitempty"`
	RequestDigest  string      `json:"request_digest,omitempty"`
	Input          *StartInput `json:"input,omitempty"`
	ResolvedCommit string      `json:"resolved_commit,omitempty"`
	State          State       `json:"state"`
	Stage          Stage       `json:"stage"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"updated_at,omitempty"`
	StartedAt      *time.Time  `json:"started_at,omitempty"`
	FinishedAt     *time.Time  `json:"finished_at,omitempty"`
	Error          *JobError   `json:"error,omitempty"`
	Artifact       *Artifact   `json:"artifact,omitempty"`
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
	Code        string
	Message     string
	ActiveJobID string
	Cause       error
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

func ValidateRequestID(requestID string) error {
	if requestID == "" {
		return nil
	}
	if strings.TrimSpace(requestID) != requestID || !requestIDPattern.MatchString(requestID) {
		return errors.New("request_id must be 1-128 safe characters")
	}
	return nil
}

func ValidateJobID(jobID string) error {
	if !jobIDPattern.MatchString(jobID) || strings.Contains(jobID, "..") {
		return errors.New("invalid build job id")
	}
	return nil
}

var ErrPluginNotFound = errors.New("plugin not registered")
