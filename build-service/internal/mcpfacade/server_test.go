package mcpfacade

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

type stubBuildService struct {
	listRequest  buildtarget.ListRequest
	startRequest buildtarget.StartRequest
	startErr     error
	logJobID     string
	logAfter     int64
	logLimit     int
}

func (s *stubBuildService) Start(_ context.Context, request buildtarget.StartRequest) (buildtarget.Job, error) {
	s.startRequest = request
	if s.startErr != nil {
		return buildtarget.Job{}, s.startErr
	}
	return buildtarget.Job{JobID: "job-start", State: buildtarget.StateRunning, CreatedAt: time.Now()}, nil
}

func (s *stubBuildService) Log(_ context.Context, jobID string, after int64, limit int) (buildtarget.LogChunk, error) {
	s.logJobID, s.logAfter, s.logLimit = jobID, after, limit
	return buildtarget.LogChunk{Text: "abc", NextAfter: 3, EOF: true}, nil
}

func (s *stubBuildService) Status(context.Context, string) (buildtarget.Job, error) {
	return buildtarget.Job{}, nil
}

func (s *stubBuildService) Artifact(context.Context, string) (buildtarget.Artifact, error) {
	return buildtarget.Artifact{ProducerService: "build-service", ProducerJobID: "job-start"}, nil
}

func (s *stubBuildService) List(_ context.Context, request buildtarget.ListRequest) (buildtarget.ListResult, error) {
	s.listRequest = request
	if request.States != nil && len(request.States) == 0 {
		return buildtarget.ListResult{}, &buildtarget.BuildError{
			Code: buildtarget.ErrorInvalidArgument, Message: "states must not be empty",
		}
	}
	now := time.Date(2026, 11, 8, 5, 0, 0, 0, time.UTC)
	return buildtarget.ListResult{
		Items: []buildtarget.JobListEntry{{
			Job: buildtarget.Job{
				JobID: "job-list", TargetID: "macos-electron", State: buildtarget.StateFailed,
				Stage: buildtarget.StageFinished, RequestedRef: "main", ResolvedCommit: strings.Repeat("a", 40),
				CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
			},
			EvidenceRefs: []buildtarget.EvidenceRef{{Kind: "job_record", Path: "/tmp/job.json"}},
		}},
		HasMore: true,
		Issues: []buildtarget.ListIssue{{
			Code: "corrupt_job_record", JobID: "job-corrupt", Path: "/tmp/corrupt/job.json",
		}},
	}, nil
}

func TestBuildListMCPContract(t *testing.T) {
	service := &stubBuildService{}
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := newServer(service).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "build-list-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == "build.list" || tool.Name == "build.log" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatalf("build.list annotations = %+v", tool.Annotations)
			}
		}
		if tool.Name == "build.start" {
			property := schemaProperty(t, tool, "request_id")
			if property["minLength"] != float64(1) || property["maxLength"] != float64(128) || property["pattern"] == "" {
				t.Fatalf("request_id schema = %+v", property)
			}
		}
		if tool.Name == "build.log" {
			after := schemaProperty(t, tool, "after")
			limit := schemaProperty(t, tool, "limit_bytes")
			if after["minimum"] != float64(0) || limit["minimum"] != float64(1) || limit["maximum"] != float64(262144) {
				t.Fatalf("build.log schema after=%+v limit=%+v", after, limit)
			}
		}
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "build.artifact,build.list,build.log,build.start,build.status"; got != want {
		t.Fatalf("tool names = %q, want %q", got, want)
	}

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.list",
		Arguments: map[string]any{
			"states":    []string{"running", "failed"},
			"target_id": "macos-electron",
			"limit":     1,
		},
	})
	if err != nil || result.IsError {
		t.Fatalf("build.list result = %+v, err = %v", result, err)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var output listOutput
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Items) != 1 || !output.HasMore || len(output.Issues) != 1 {
		t.Fatalf("output = %+v", output)
	}
	if output.Items[0].UpdatedAt.IsZero() || len(output.Items[0].EvidenceRefs) != 1 {
		t.Fatalf("item = %+v", output.Items[0])
	}
	if len(service.listRequest.States) != 2 || service.listRequest.TargetID != "macos-electron" || service.listRequest.Limit != 1 {
		t.Fatalf("list request = %+v", service.listRequest)
	}
	emptyStates, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.list", Arguments: map[string]any{"states": []string{}},
	})
	if err != nil || !emptyStates.IsError {
		t.Fatalf("empty states result = %+v, err = %v", emptyStates, err)
	}

	started, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "build.start", Arguments: map[string]any{
		"target_id": "macos-electron", "ref": "main", "request_id": "pipeline-7:build",
	}})
	if err != nil || started.IsError || service.startRequest.RequestID == nil || *service.startRequest.RequestID != "pipeline-7:build" {
		t.Fatalf("build.start result = %+v, request = %+v, err = %v", started, service.startRequest, err)
	}
	emptyRequestID, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.start", Arguments: map[string]any{"target_id": "macos-electron", "request_id": ""},
	})
	if err != nil || !emptyRequestID.IsError {
		t.Fatalf("empty request_id result = %+v, err = %v", emptyRequestID, err)
	}
	requireStructuredToolError(t, emptyRequestID, buildtarget.ErrorInvalidArgument, "")
	logResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "build.log", Arguments: map[string]any{
		"job_id": "job-start", "after": 7, "limit_bytes": 32,
	}})
	if err != nil || logResult.IsError || service.logJobID != "job-start" || service.logAfter != 7 || service.logLimit != 32 {
		t.Fatalf("build.log result = %+v, err = %v", logResult, err)
	}
	artifactResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.artifact", Arguments: map[string]any{"job_id": "job-start"},
	})
	if err != nil || artifactResult.IsError {
		t.Fatalf("build.artifact result = %+v, err = %v", artifactResult, err)
	}
	artifactRaw, _ := json.Marshal(artifactResult.StructuredContent)
	var artifact artifactOutput
	if err := json.Unmarshal(artifactRaw, &artifact); err != nil || artifact.ProducerService != "build-service" || artifact.ProducerJobID != "job-start" {
		t.Fatalf("build.artifact output = %+v, err = %v", artifact, err)
	}
	invalidOffset, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.log", Arguments: map[string]any{"job_id": "job-start", "after": -1},
	})
	if err != nil || !invalidOffset.IsError {
		t.Fatalf("invalid log offset result = %+v, err = %v", invalidOffset, err)
	}
	requireStructuredToolError(t, invalidOffset, buildtarget.ErrorInvalidLogOffset, "")
	invalidLimit, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "build.log", Arguments: map[string]any{"job_id": "job-start", "limit_bytes": 262145},
	})
	if err != nil || !invalidLimit.IsError {
		t.Fatalf("invalid log limit result = %+v, err = %v", invalidLimit, err)
	}
	requireStructuredToolError(t, invalidLimit, buildtarget.ErrorInvalidArgument, "")

	service.startErr = &buildtarget.BuildError{Code: buildtarget.ErrorInvalidTarget, Message: "target is not configured"}
	invalidTarget, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "build.start", Arguments: map[string]any{"target_id": "missing"}})
	if err != nil || !invalidTarget.IsError {
		t.Fatalf("invalid target result = %+v, err = %v", invalidTarget, err)
	}
	requireStructuredToolError(t, invalidTarget, buildtarget.ErrorInvalidTarget, "")
	service.startErr = &buildtarget.BuildError{Code: buildtarget.ErrorIdempotencyConflict, Message: "request_id conflict"}
	conflict, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "build.start", Arguments: map[string]any{
		"target_id": "macos-electron", "request_id": "pipeline-conflict:build",
	}})
	if err != nil || !conflict.IsError {
		t.Fatalf("idempotency conflict result = %+v, err = %v", conflict, err)
	}
	requireStructuredToolError(t, conflict, buildtarget.ErrorIdempotencyConflict, "")
	service.startErr = &buildtarget.BuildError{
		Code: buildtarget.ErrorBuildBusy, Message: "build is running", ActiveJobID: "job-active",
	}
	busy, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "build.start", Arguments: map[string]any{"target_id": "macos-electron"}})
	if err != nil || !busy.IsError {
		t.Fatalf("build busy result = %+v, err = %v", busy, err)
	}
	requireStructuredToolError(t, busy, buildtarget.ErrorBuildBusy, "job-active")
}

func schemaProperty(t *testing.T, tool *mcp.Tool, name string) map[string]any {
	t.Helper()
	data, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("tool %s schema has no properties: %+v", tool.Name, schema)
	}
	property, ok := properties[name].(map[string]any)
	if !ok {
		t.Fatalf("tool %s schema has no %s property: %+v", tool.Name, name, properties)
	}
	return property
}

func requireStructuredToolError(t *testing.T, result *mcp.CallToolResult, code, activeJobID string) {
	t.Helper()
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Code        string `json:"code"`
		Message     string `json:"message"`
		ActiveJobID string `json:"active_job_id,omitempty"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatalf("decode structured error: %v\n%s", err, data)
	}
	if output.Code != code || output.Message == "" || output.ActiveJobID != activeJobID {
		t.Fatalf("structured error = %+v, want code=%q active_job_id=%q", output, code, activeJobID)
	}
}
