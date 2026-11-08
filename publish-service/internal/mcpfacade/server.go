package mcpfacade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

type PublishService interface {
	Start(ctx context.Context, request publishtarget.StartRequest) (publishtarget.Job, error)
	Status(ctx context.Context, jobID string) (publishtarget.Job, error)
	List(ctx context.Context, request publishtarget.ListRequest) (publishtarget.ListResult, error)
	Artifact(ctx context.Context, jobID string) (publishtarget.PublishedArtifact, error)
}

type startInput struct {
	TargetID       string `json:"target_id" jsonschema:"configured publish target id"`
	ArtifactPath   string `json:"artifact_path" jsonschema:"absolute path to the verified build artifact"`
	ArtifactSHA256 string `json:"artifact_sha256" jsonschema:"lowercase SHA-256 of the build artifact"`
	Version        string `json:"version" jsonschema:"release version recorded for this publish job"`
}

type startOutput struct {
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type jobInput struct {
	JobID string `json:"job_id" jsonschema:"publish job id returned by publish.start"`
}

type listInput struct {
	States   []string `json:"states,omitempty" jsonschema:"optional non-empty unique job states"`
	TargetID string   `json:"target_id,omitempty" jsonschema:"optional exact historical target id"`
	Limit    int      `json:"limit,omitempty" jsonschema:"maximum items from 1 through 100; defaults to 20"`
}

type statusOutput struct {
	JobID             string                           `json:"job_id"`
	TargetID          string                           `json:"target_id"`
	PluginID          string                           `json:"plugin_id"`
	ReleaseVersion    string                           `json:"release_version"`
	State             string                           `json:"state"`
	Stage             string                           `json:"stage"`
	CreatedAt         time.Time                        `json:"created_at"`
	UpdatedAt         time.Time                        `json:"updated_at"`
	StartedAt         *time.Time                       `json:"started_at"`
	FinishedAt        *time.Time                       `json:"finished_at"`
	SourceArtifact    *publishtarget.SourceArtifact    `json:"source_artifact"`
	PublishedArtifact *publishtarget.PublishedArtifact `json:"published_artifact"`
	Error             *publishtarget.JobError          `json:"error"`
	EvidenceRefs      []publishtarget.EvidenceRef      `json:"evidence_refs,omitempty"`
}

type listOutput struct {
	Items   []statusOutput            `json:"items"`
	HasMore bool                      `json:"has_more"`
	Issues  []publishtarget.ListIssue `json:"issues"`
}

type artifactOutput struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Version     string `json:"version"`
}

func New(service PublishService) http.Handler {
	server := newServer(service)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		nil,
	)
}

func newServer(service PublishService) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "polyforge-publish-service",
		Version: "0.1.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "publish.start",
		Title:       "Start a publish",
		Description: "Start one publish job for a configured target. This operation is not idempotent.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: false,
			ReadOnlyHint:   false,
		},
	}, func(
		ctx context.Context,
		_ *mcp.CallToolRequest,
		input startInput,
	) (*mcp.CallToolResult, startOutput, error) {
		if strings.TrimSpace(input.TargetID) == "" {
			return nil, startOutput{}, toolError(publishtarget.ErrorInvalidArgument, "target_id is required")
		}
		job, err := service.Start(ctx, publishtarget.StartRequest{
			TargetID:       input.TargetID,
			ArtifactPath:   input.ArtifactPath,
			ArtifactSHA256: input.ArtifactSHA256,
			ReleaseVersion: input.Version,
		})
		if err != nil {
			return nil, startOutput{}, mapError(err)
		}
		return nil, startOutput{
			JobID:     job.JobID,
			State:     string(job.State),
			CreatedAt: job.CreatedAt,
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "publish.status",
		Title:       "Get publish status",
		Description: "Read the current state and release metadata of a publish job.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(
		ctx context.Context,
		_ *mcp.CallToolRequest,
		input jobInput,
	) (*mcp.CallToolResult, statusOutput, error) {
		if strings.TrimSpace(input.JobID) == "" {
			return nil, statusOutput{}, toolError(publishtarget.ErrorInvalidArgument, "job_id is required")
		}
		job, err := service.Status(ctx, input.JobID)
		if err != nil {
			return nil, statusOutput{}, mapError(err)
		}
		return nil, statusFromJob(job, nil), nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "publish.list",
		Title:       "List publish jobs",
		Description: "Read recent persisted publish jobs with optional state and target filters.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(
		ctx context.Context,
		_ *mcp.CallToolRequest,
		input listInput,
	) (*mcp.CallToolResult, listOutput, error) {
		states := make([]publishtarget.State, len(input.States))
		if input.States == nil {
			states = nil
		} else {
			for index, state := range input.States {
				states[index] = publishtarget.State(state)
			}
		}
		result, err := service.List(ctx, publishtarget.ListRequest{
			States:   states,
			TargetID: input.TargetID,
			Limit:    input.Limit,
		})
		if err != nil {
			return nil, listOutput{}, mapError(err)
		}
		items := make([]statusOutput, len(result.Items))
		for index, item := range result.Items {
			items[index] = statusFromJob(item.Job, item.EvidenceRefs)
		}
		issues := append([]publishtarget.ListIssue(nil), result.Issues...)
		if issues == nil {
			issues = []publishtarget.ListIssue{}
		}
		return nil, listOutput{Items: items, HasMore: result.HasMore, Issues: issues}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "publish.artifact",
		Title:       "Get published artifact",
		Description: "Read the local distributable path, size, SHA-256, and version for a succeeded publish.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(
		ctx context.Context,
		_ *mcp.CallToolRequest,
		input jobInput,
	) (*mcp.CallToolResult, artifactOutput, error) {
		if strings.TrimSpace(input.JobID) == "" {
			return nil, artifactOutput{}, toolError(publishtarget.ErrorInvalidArgument, "job_id is required")
		}
		artifact, err := service.Artifact(ctx, input.JobID)
		if err != nil {
			return nil, artifactOutput{}, mapError(err)
		}
		return nil, artifactOutput{
			Name:        artifact.Name,
			Path:        artifact.Path,
			SizeBytes:   artifact.SizeBytes,
			SHA256:      artifact.SHA256,
			ContentType: artifact.ContentType,
			Version:     artifact.Version,
		}, nil
	})

	return server
}

func statusFromJob(job publishtarget.Job, evidenceRefs []publishtarget.EvidenceRef) statusOutput {
	return statusOutput{
		JobID:             job.JobID,
		TargetID:          job.TargetID,
		PluginID:          job.PluginID,
		ReleaseVersion:    job.ReleaseVersion,
		State:             string(job.State),
		Stage:             string(job.Stage),
		CreatedAt:         job.CreatedAt,
		UpdatedAt:         job.UpdatedAt,
		StartedAt:         job.StartedAt,
		FinishedAt:        job.FinishedAt,
		SourceArtifact:    job.SourceArtifact,
		PublishedArtifact: job.PublishedArtifact,
		Error:             job.Error,
		EvidenceRefs:      evidenceRefs,
	}
}

func mapError(err error) error {
	var coded publishtarget.CodedError
	if errors.As(err, &coded) {
		code := coded.ErrorCode()
		if code == "" {
			code = publishtarget.ErrorInternal
		}
		message := coded.Error()
		if message == "" {
			message = "publish request failed"
		}
		return toolError(code, message)
	}
	return toolError(publishtarget.ErrorInternal, "internal publish service error")
}

func toolError(code, message string) error {
	return fmt.Errorf("%s: %s", code, message)
}
