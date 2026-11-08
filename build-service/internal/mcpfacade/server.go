package mcpfacade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

type BuildService interface {
	Start(ctx context.Context, targetID, ref string) (buildtarget.Job, error)
	Status(ctx context.Context, jobID string) (buildtarget.Job, error)
	List(ctx context.Context, request buildtarget.ListRequest) (buildtarget.ListResult, error)
	Artifact(ctx context.Context, jobID string) (buildtarget.Artifact, error)
}

type startInput struct {
	TargetID string `json:"target_id" jsonschema:"configured build target id"`
	Ref      string `json:"ref,omitempty" jsonschema:"optional Git ref; defaults to the target configuration"`
}

type startOutput struct {
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type jobInput struct {
	JobID string `json:"job_id" jsonschema:"build job id returned by build.start"`
}

type listInput struct {
	States   []string `json:"states,omitempty" jsonschema:"optional non-empty unique job states"`
	TargetID string   `json:"target_id,omitempty" jsonschema:"optional exact historical target id"`
	Limit    int      `json:"limit,omitempty" jsonschema:"maximum items from 1 through 100; defaults to 20"`
}

type statusOutput struct {
	JobID          string                    `json:"job_id"`
	TargetID       string                    `json:"target_id"`
	State          string                    `json:"state"`
	Stage          string                    `json:"stage"`
	RequestedRef   string                    `json:"requested_ref"`
	ResolvedCommit string                    `json:"resolved_commit,omitempty"`
	CreatedAt      time.Time                 `json:"created_at"`
	UpdatedAt      time.Time                 `json:"updated_at"`
	StartedAt      *time.Time                `json:"started_at"`
	FinishedAt     *time.Time                `json:"finished_at"`
	Error          *buildtarget.JobError     `json:"error"`
	Artifact       *buildtarget.Artifact     `json:"artifact"`
	EvidenceRefs   []buildtarget.EvidenceRef `json:"evidence_refs,omitempty"`
}

type listOutput struct {
	Items   []statusOutput          `json:"items"`
	HasMore bool                    `json:"has_more"`
	Issues  []buildtarget.ListIssue `json:"issues"`
}

type artifactOutput struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

func New(service BuildService) http.Handler {
	server := newServer(service)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		nil,
	)
}

func newServer(service BuildService) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "polyforge-build-service",
		Version: "0.1.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "build.start",
		Title:       "Start a build",
		Description: "Start one build job for a configured target. This operation is not idempotent.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: false,
			ReadOnlyHint:   false,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input startInput) (*mcp.CallToolResult, startOutput, error) {
		if strings.TrimSpace(input.TargetID) == "" {
			return nil, startOutput{}, toolError(buildtarget.ErrorInvalidArgument, "target_id is required")
		}
		job, err := service.Start(ctx, input.TargetID, input.Ref)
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
		Name:        "build.status",
		Title:       "Get build status",
		Description: "Read the current state and metadata of a build job.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input jobInput) (*mcp.CallToolResult, statusOutput, error) {
		if strings.TrimSpace(input.JobID) == "" {
			return nil, statusOutput{}, toolError(buildtarget.ErrorInvalidArgument, "job_id is required")
		}
		job, err := service.Status(ctx, input.JobID)
		if err != nil {
			return nil, statusOutput{}, mapError(err)
		}
		return nil, statusFromJob(job, nil), nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "build.list",
		Title:       "List build jobs",
		Description: "Read recent persisted build jobs with optional state and target filters.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(
		ctx context.Context,
		_ *mcp.CallToolRequest,
		input listInput,
	) (*mcp.CallToolResult, listOutput, error) {
		states := make([]buildtarget.State, len(input.States))
		if input.States == nil {
			states = nil
		} else {
			for index, state := range input.States {
				states[index] = buildtarget.State(state)
			}
		}
		result, err := service.List(ctx, buildtarget.ListRequest{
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
		issues := append([]buildtarget.ListIssue(nil), result.Issues...)
		if issues == nil {
			issues = []buildtarget.ListIssue{}
		}
		return nil, listOutput{Items: items, HasMore: result.HasMore, Issues: issues}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "build.artifact",
		Title:       "Get build artifact",
		Description: "Read the local artifact path, size, and SHA-256 for a succeeded build.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input jobInput) (*mcp.CallToolResult, artifactOutput, error) {
		if strings.TrimSpace(input.JobID) == "" {
			return nil, artifactOutput{}, toolError(buildtarget.ErrorInvalidArgument, "job_id is required")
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
		}, nil
	})

	return server
}

func statusFromJob(job buildtarget.Job, evidenceRefs []buildtarget.EvidenceRef) statusOutput {
	return statusOutput{
		JobID:          job.JobID,
		TargetID:       job.TargetID,
		State:          string(job.State),
		Stage:          string(job.Stage),
		RequestedRef:   job.RequestedRef,
		ResolvedCommit: job.ResolvedCommit,
		CreatedAt:      job.CreatedAt,
		UpdatedAt:      job.UpdatedAt,
		StartedAt:      job.StartedAt,
		FinishedAt:     job.FinishedAt,
		Error:          job.Error,
		Artifact:       job.Artifact,
		EvidenceRefs:   evidenceRefs,
	}
}

func mapError(err error) error {
	var coded buildtarget.CodedError
	if errors.As(err, &coded) {
		code := coded.ErrorCode()
		if code == "" {
			code = buildtarget.ErrorInternal
		}
		message := coded.Error()
		if message == "" {
			message = "build request failed"
		}
		return toolError(code, message)
	}
	return toolError(buildtarget.ErrorInternal, "internal build service error")
}

func toolError(code, message string) error {
	return fmt.Errorf("%s: %s", code, message)
}
