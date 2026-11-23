package publishtarget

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
	StageVerifyingArtifact Stage = "verifying_artifact"
	StagePublishing        Stage = "publishing"
	StageStoringArtifact   Stage = "storing_artifact"
	StageFinished          Stage = "finished"
)

func (s Stage) Valid() bool {
	switch s {
	case StageVerifyingArtifact, StagePublishing, StageStoringArtifact, StageFinished:
		return true
	default:
		return false
	}
}

const (
	ErrorInvalidArgument       = "invalid_argument"
	ErrorInvalidTarget         = "invalid_target"
	ErrorIdempotencyConflict   = "idempotency_conflict"
	ErrorPublishBusy           = "publish_busy"
	ErrorJobNotFound           = "job_not_found"
	ErrorLogNotReady           = "log_not_ready"
	ErrorInvalidLogOffset      = "invalid_log_offset"
	ErrorSourceArtifactInvalid = "source_artifact_invalid"
	ErrorArtifactNotReady      = "artifact_not_ready"
	ErrorPrerequisiteMissing   = "prerequisite_missing"
	ErrorPublishFailed         = "publish_failed"
	ErrorInternal              = "internal"
)

const (
	DefaultLogLimitBytes = 64 * 1024
	MaxLogLimitBytes     = 256 * 1024
)

var (
	versionPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	sha256Pattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	jobIDPattern        = regexp.MustCompile(`^publish-[A-Za-z0-9-]+$`)
	requestIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	ErrLogNotReady      = errors.New("publish log is not ready")
	ErrInvalidLogOffset = errors.New("invalid publish log offset")
)

type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type SourceArtifact struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type PublishedArtifact struct {
	ProducerService string `json:"producer_service"`
	ProducerJobID   string `json:"producer_job_id"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	SizeBytes       int64  `json:"size_bytes"`
	SHA256          string `json:"sha256"`
	ContentType     string `json:"content_type"`
	Version         string `json:"version,omitempty"`
}

type StartInput struct {
	TargetID       string `json:"target_id"`
	ArtifactPath   string `json:"artifact_path"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	ReleaseVersion string `json:"version"`
}

type LogChunk struct {
	Text      string `json:"text"`
	NextAfter int64  `json:"next_after"`
	EOF       bool   `json:"eof"`
	Truncated bool   `json:"truncated"`
}

type Job struct {
	Version           int                `json:"version"`
	JobID             string             `json:"job_id"`
	TargetID          string             `json:"target_id"`
	PluginID          string             `json:"plugin_id"`
	ReleaseVersion    string             `json:"release_version"`
	RequestID         string             `json:"request_id,omitempty"`
	RequestDigest     string             `json:"request_digest,omitempty"`
	Input             *StartInput        `json:"input,omitempty"`
	State             State              `json:"state"`
	Stage             Stage              `json:"stage"`
	CreatedAt         time.Time          `json:"created_at"`
	UpdatedAt         time.Time          `json:"updated_at,omitempty"`
	StartedAt         *time.Time         `json:"started_at,omitempty"`
	FinishedAt        *time.Time         `json:"finished_at,omitempty"`
	SourceArtifact    *SourceArtifact    `json:"source_artifact,omitempty"`
	PublishedArtifact *PublishedArtifact `json:"published_artifact,omitempty"`
	Error             *JobError          `json:"error,omitempty"`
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

type Target struct {
	ID       string          `json:"id"`
	Plugin   string          `json:"plugin"`
	Settings json.RawMessage `json:"settings"`
}

type StartRequest struct {
	TargetID       string
	ArtifactPath   string
	ArtifactSHA256 string
	ReleaseVersion string
	RequestID      *string
}

type PublishRequest struct {
	TargetID       string
	ReleaseVersion string
	SourceArtifact SourceArtifact
	Workspace      string
	Settings       json.RawMessage
	Log            io.Writer
	Env            []string
}

type ArtifactCandidate struct {
	Path        string
	FileName    string
	ContentType string
}

type Plugin interface {
	ID() string
	Validate(settings json.RawMessage) error
	Publish(ctx context.Context, request PublishRequest) (ArtifactCandidate, error)
}

type PluginResolver interface {
	Resolve(id string) (Plugin, error)
}

type PrerequisiteChecker interface {
	CheckPrerequisites(ctx context.Context) error
}

// EnvironmentProvider lets a plugin declare the non-secret environment
// references it needs without teaching the platform core about a channel.
type EnvironmentProvider interface {
	EnvironmentNames(settings json.RawMessage) ([]string, error)
}

// SecretProvider lets a plugin nominate sensitive values that the generic
// redaction boundary must remove from logs and durable records.
type SecretProvider interface {
	SecretEnvironmentValues(settings json.RawMessage, env []string) []string
}

type CodedError interface {
	error
	ErrorCode() string
}

type PublishError struct {
	Code        string
	Message     string
	ActiveJobID string
	Cause       error
}

func (e *PublishError) Error() string {
	return e.Message
}

func (e *PublishError) Unwrap() error {
	return e.Cause
}

func (e *PublishError) ErrorCode() string {
	return e.Code
}

func ValidateVersion(version string) error {
	if !versionPattern.MatchString(version) {
		return errors.New("version must be 1-64 safe characters")
	}
	return nil
}

func ValidateSHA256(value string) error {
	if !sha256Pattern.MatchString(value) {
		return errors.New("artifact_sha256 must be 64 lowercase hexadecimal characters")
	}
	return nil
}

func ValidateJobID(jobID string) error {
	if !jobIDPattern.MatchString(jobID) || strings.Contains(jobID, "..") {
		return errors.New("invalid publish job id")
	}
	return nil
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

var ErrPluginNotFound = errors.New("plugin not registered")
