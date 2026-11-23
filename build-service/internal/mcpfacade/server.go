package mcpfacade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

type BuildService interface {
	Start(ctx context.Context, request buildtarget.StartRequest) (buildtarget.Job, error)
	Status(ctx context.Context, jobID string) (buildtarget.Job, error)
	List(ctx context.Context, request buildtarget.ListRequest) (buildtarget.ListResult, error)
	Artifact(ctx context.Context, jobID string) (buildtarget.Artifact, error)
	Log(ctx context.Context, jobID string, after int64, limitBytes int) (buildtarget.LogChunk, error)
}

type startInput struct {
	TargetID  string  `json:"target_id" jsonschema:"configured build target id"`
	Ref       string  `json:"ref,omitempty" jsonschema:"optional Git ref; defaults to the target configuration"`
	RequestID *string `json:"request_id,omitempty" jsonschema:"optional idempotency key of 1-128 safe characters"`
}

type startOutput struct {
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type jobInput struct {
	JobID string `json:"job_id" jsonschema:"build job id returned by build.start"`
}

type logInput struct {
	JobID      string `json:"job_id" jsonschema:"build job id returned by build.start"`
	After      int64  `json:"after,omitempty" jsonschema:"zero-based byte offset; defaults to 0"`
	LimitBytes *int   `json:"limit_bytes,omitempty" jsonschema:"maximum bytes to return; defaults to 65536 and cannot exceed 262144"`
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
	RequestID      string                    `json:"request_id,omitempty"`
	Input          *buildtarget.StartInput   `json:"input,omitempty"`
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
	ProducerService string `json:"producer_service"`
	ProducerJobID   string `json:"producer_job_id"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	SizeBytes       int64  `json:"size_bytes"`
	SHA256          string `json:"sha256"`
	ContentType     string `json:"content_type"`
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

	server.AddTool(&mcp.Tool{
		Name:        "build.start",
		Title:       "Start a build",
		Description: "Start one build job for a configured target. Supplying request_id makes retries idempotent for the same normalized input.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: false,
			ReadOnlyHint:   false,
		},
		InputSchema:  startSchema(),
		OutputSchema: mustSchema[startOutput](),
	}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input startInput
		if err := decodeInput(request, &input); err != nil {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "invalid build.start input", "")), nil
		}
		if strings.TrimSpace(input.TargetID) == "" {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "target_id is required", "")), nil
		}
		if input.RequestID != nil {
			if *input.RequestID == "" {
				return errorResult(toolError(buildtarget.ErrorInvalidArgument, "request_id must not be empty when provided", "")), nil
			}
			if err := buildtarget.ValidateRequestID(*input.RequestID); err != nil {
				return errorResult(toolError(buildtarget.ErrorInvalidArgument, err.Error(), "")), nil
			}
		}
		job, err := service.Start(ctx, buildtarget.StartRequest{TargetID: input.TargetID, Ref: input.Ref, RequestID: input.RequestID})
		if err != nil {
			return errorResult(mapError(err)), nil
		}
		return successResult(startOutput{
			JobID:     job.JobID,
			State:     string(job.State),
			CreatedAt: job.CreatedAt,
		}), nil
	})

	server.AddTool(&mcp.Tool{
		Name: "build.log", Title: "Read build log",
		Description:  "Read a bounded redacted byte range from the durable log owned by a build job.",
		Annotations:  &mcp.ToolAnnotations{IdempotentHint: true, ReadOnlyHint: true},
		InputSchema:  logSchema(),
		OutputSchema: mustSchema[buildtarget.LogChunk](),
	}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input logInput
		if err := decodeInput(request, &input); err != nil {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "invalid build.log input", "")), nil
		}
		if strings.TrimSpace(input.JobID) == "" {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "job_id is required", "")), nil
		}
		if input.After < 0 {
			return errorResult(toolError(buildtarget.ErrorInvalidLogOffset, "after must not be negative", "")), nil
		}
		limitBytes := 0
		if input.LimitBytes != nil {
			limitBytes = *input.LimitBytes
			if limitBytes < 1 || limitBytes > buildtarget.MaxLogLimitBytes {
				return errorResult(toolError(buildtarget.ErrorInvalidArgument, "limit_bytes is outside the allowed range", "")), nil
			}
		}
		chunk, err := service.Log(ctx, input.JobID, input.After, limitBytes)
		if err != nil {
			return errorResult(mapError(err)), nil
		}
		return successResult(chunk), nil
	})

	server.AddTool(&mcp.Tool{
		Name:        "build.status",
		Title:       "Get build status",
		Description: "Read the current state and metadata of a build job.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
		InputSchema:  mustSchema[jobInput](),
		OutputSchema: mustSchema[statusOutput](),
	}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input jobInput
		if err := decodeInput(request, &input); err != nil {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "invalid build.status input", "")), nil
		}
		if strings.TrimSpace(input.JobID) == "" {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "job_id is required", "")), nil
		}
		job, err := service.Status(ctx, input.JobID)
		if err != nil {
			return errorResult(mapError(err)), nil
		}
		return successResult(statusFromJob(job, nil)), nil
	})

	server.AddTool(&mcp.Tool{
		Name:        "build.list",
		Title:       "List build jobs",
		Description: "Read recent persisted build jobs with optional state and target filters.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
		InputSchema:  mustSchema[listInput](),
		OutputSchema: mustSchema[listOutput](),
	}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input listInput
		if err := decodeInput(request, &input); err != nil {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "invalid build.list input", "")), nil
		}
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
			return errorResult(mapError(err)), nil
		}
		items := make([]statusOutput, len(result.Items))
		for index, item := range result.Items {
			items[index] = statusFromJob(item.Job, item.EvidenceRefs)
		}
		issues := append([]buildtarget.ListIssue(nil), result.Issues...)
		if issues == nil {
			issues = []buildtarget.ListIssue{}
		}
		return successResult(listOutput{Items: items, HasMore: result.HasMore, Issues: issues}), nil
	})

	server.AddTool(&mcp.Tool{
		Name:        "build.artifact",
		Title:       "Get build artifact",
		Description: "Read the local artifact path, size, and SHA-256 for a succeeded build.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint: true,
			ReadOnlyHint:   true,
		},
		InputSchema:  mustSchema[jobInput](),
		OutputSchema: mustSchema[artifactOutput](),
	}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input jobInput
		if err := decodeInput(request, &input); err != nil {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "invalid build.artifact input", "")), nil
		}
		if strings.TrimSpace(input.JobID) == "" {
			return errorResult(toolError(buildtarget.ErrorInvalidArgument, "job_id is required", "")), nil
		}
		artifact, err := service.Artifact(ctx, input.JobID)
		if err != nil {
			return errorResult(mapError(err)), nil
		}
		return successResult(artifactOutput{
			ProducerService: artifact.ProducerService,
			ProducerJobID:   artifact.ProducerJobID,
			Name:            artifact.Name, Path: artifact.Path, SizeBytes: artifact.SizeBytes,
			SHA256: artifact.SHA256, ContentType: artifact.ContentType,
		}), nil
	})

	return server
}

func startSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[startInput](nil)
	if err != nil {
		panic(err)
	}
	minimum, maximum := 1, 128
	requestID := schema.Properties["request_id"]
	requestID.MinLength = &minimum
	requestID.MaxLength = &maximum
	requestID.Pattern = `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`
	return schema
}

func logSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[logInput](nil)
	if err != nil {
		panic(err)
	}
	zero, one, maximum := float64(0), float64(1), float64(buildtarget.MaxLogLimitBytes)
	schema.Properties["after"].Minimum = &zero
	schema.Properties["limit_bytes"].Minimum = &one
	schema.Properties["limit_bytes"].Maximum = &maximum
	return schema
}

func mustSchema[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	return schema
}

func decodeInput[T any](request *mcp.CallToolRequest, destination *T) error {
	data := request.Params.Arguments
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(destination)
}

func successResult(output any) *mcp.CallToolResult {
	data, err := json.Marshal(output)
	if err != nil {
		return errorResult(toolError(buildtarget.ErrorInternal, "could not encode tool output", ""))
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}, StructuredContent: json.RawMessage(data),
	}
}

func errorResult(err error) *mcp.CallToolResult {
	result := &mcp.CallToolResult{}
	result.SetError(err)
	var structured map[string]any
	if json.Unmarshal([]byte(err.Error()), &structured) == nil {
		result.StructuredContent = structured
	}
	return result
}

func statusFromJob(job buildtarget.Job, evidenceRefs []buildtarget.EvidenceRef) statusOutput {
	return statusOutput{
		JobID:          job.JobID,
		TargetID:       job.TargetID,
		State:          string(job.State),
		Stage:          string(job.Stage),
		RequestedRef:   job.RequestedRef,
		ResolvedCommit: job.ResolvedCommit,
		RequestID:      job.RequestID,
		Input:          job.Input,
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
	var buildErr *buildtarget.BuildError
	if errors.As(err, &buildErr) {
		code := buildErr.Code
		if code == "" {
			code = buildtarget.ErrorInternal
		}
		message := buildErr.Message
		if message == "" {
			message = "build request failed"
		}
		return toolError(code, message, buildErr.ActiveJobID)
	}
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
		return toolError(code, message, "")
	}
	return toolError(buildtarget.ErrorInternal, "internal build service error", "")
}

func toolError(code, message, activeJobID string) error {
	payload := struct {
		Code        string `json:"code"`
		Message     string `json:"message"`
		ActiveJobID string `json:"active_job_id,omitempty"`
	}{Code: code, Message: message, ActiveJobID: activeJobID}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%s: %s", code, message)
	}
	return errors.New(string(data))
}
