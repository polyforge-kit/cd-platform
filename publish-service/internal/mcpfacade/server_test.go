package mcpfacade

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

type stubPublishService struct {
	listRequest  publishtarget.ListRequest
	startRequest publishtarget.StartRequest
	startErr     error
	logJobID     string
	logAfter     int64
	logLimit     int
}

func (s *stubPublishService) Start(_ context.Context, request publishtarget.StartRequest) (publishtarget.Job, error) {
	s.startRequest = request
	if s.startErr != nil {
		return publishtarget.Job{}, s.startErr
	}
	return publishtarget.Job{JobID: "publish-start", State: publishtarget.StateRunning, CreatedAt: time.Now()}, nil
}

func (s *stubPublishService) Status(context.Context, string) (publishtarget.Job, error) {
	return publishtarget.Job{}, nil
}

func (s *stubPublishService) Artifact(context.Context, string) (publishtarget.PublishedArtifact, error) {
	return publishtarget.PublishedArtifact{ProducerService: "publish-service", ProducerJobID: "publish-start"}, nil
}

func (s *stubPublishService) Log(_ context.Context, jobID string, after int64, limit int) (publishtarget.LogChunk, error) {
	s.logJobID, s.logAfter, s.logLimit = jobID, after, limit
	return publishtarget.LogChunk{Text: "abc", NextAfter: 3, EOF: true}, nil
}

func (s *stubPublishService) List(_ context.Context, request publishtarget.ListRequest) (publishtarget.ListResult, error) {
	s.listRequest = request
	if request.States != nil && len(request.States) == 0 {
		return publishtarget.ListResult{}, &publishtarget.PublishError{
			Code: publishtarget.ErrorInvalidArgument, Message: "states must not be empty",
		}
	}
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	return publishtarget.ListResult{
		Items: []publishtarget.JobListEntry{{
			Job: publishtarget.Job{
				JobID: "publish-list", TargetID: "macos-developer-id", PluginID: "macos-developer-id",
				ReleaseVersion: "1.0.0", State: publishtarget.StateFailed, Stage: publishtarget.StageFinished,
				CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
			},
			EvidenceRefs: []publishtarget.EvidenceRef{{Kind: "job_record", Path: "/tmp/job.json"}},
		}},
		HasMore: true,
		Issues: []publishtarget.ListIssue{{
			Code: "corrupt_job_record", JobID: "publish-corrupt", Path: "/tmp/corrupt/job.json",
		}},
	}, nil
}

func TestPublishListMCPContract(t *testing.T) {
	service := &stubPublishService{}
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := newServer(service).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "publish-list-test", Version: "1.0.0"}, nil)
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
		if tool.Name == "publish.list" || tool.Name == "publish.log" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatalf("publish.list annotations = %+v", tool.Annotations)
			}
		}
		if tool.Name == "publish.start" {
			property := schemaProperty(t, tool, "request_id")
			if property["minLength"] != float64(1) || property["maxLength"] != float64(128) || property["pattern"] == "" {
				t.Fatalf("request_id schema = %+v", property)
			}
		}
		if tool.Name == "publish.log" {
			after := schemaProperty(t, tool, "after")
			limit := schemaProperty(t, tool, "limit_bytes")
			if after["minimum"] != float64(0) || limit["minimum"] != float64(1) || limit["maximum"] != float64(262144) {
				t.Fatalf("publish.log schema after=%+v limit=%+v", after, limit)
			}
		}
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "publish.artifact,publish.list,publish.log,publish.start,publish.status"; got != want {
		t.Fatalf("tool names = %q, want %q", got, want)
	}

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "publish.list",
		Arguments: map[string]any{
			"states":    []string{"running", "failed"},
			"target_id": "macos-developer-id",
			"limit":     1,
		},
	})
	if err != nil || result.IsError {
		t.Fatalf("publish.list result = %+v, err = %v", result, err)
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
	if len(service.listRequest.States) != 2 || service.listRequest.TargetID != "macos-developer-id" || service.listRequest.Limit != 1 {
		t.Fatalf("list request = %+v", service.listRequest)
	}
	emptyStates, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "publish.list", Arguments: map[string]any{"states": []string{}},
	})
	if err != nil || !emptyStates.IsError {
		t.Fatalf("empty states result = %+v, err = %v", emptyStates, err)
	}

	started, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.start", Arguments: map[string]any{
		"target_id": "macos-developer-id", "artifact_path": "/tmp/app.zip",
		"artifact_sha256": strings.Repeat("a", 64), "version": "1.0.0", "request_id": "pipeline-7:publish",
	}})
	if err != nil || started.IsError || service.startRequest.RequestID == nil || *service.startRequest.RequestID != "pipeline-7:publish" {
		t.Fatalf("publish.start result = %+v, request = %+v, err = %v", started, service.startRequest, err)
	}
	emptyRequestID, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.start", Arguments: map[string]any{
		"target_id": "macos-developer-id", "artifact_path": "/tmp/app.zip",
		"artifact_sha256": strings.Repeat("a", 64), "version": "1.0.0", "request_id": "",
	}})
	if err != nil || !emptyRequestID.IsError {
		t.Fatalf("empty request_id result = %+v, err = %v", emptyRequestID, err)
	}
	requireStructuredToolError(t, emptyRequestID, publishtarget.ErrorInvalidArgument, "")
	logResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.log", Arguments: map[string]any{
		"job_id": "publish-start", "after": 7, "limit_bytes": 32,
	}})
	if err != nil || logResult.IsError || service.logJobID != "publish-start" || service.logAfter != 7 || service.logLimit != 32 {
		t.Fatalf("publish.log result = %+v, err = %v", logResult, err)
	}
	artifactResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "publish.artifact", Arguments: map[string]any{"job_id": "publish-start"},
	})
	if err != nil || artifactResult.IsError {
		t.Fatalf("publish.artifact result = %+v, err = %v", artifactResult, err)
	}
	artifactRaw, _ := json.Marshal(artifactResult.StructuredContent)
	var artifact artifactOutput
	if err := json.Unmarshal(artifactRaw, &artifact); err != nil || artifact.ProducerService != "publish-service" || artifact.ProducerJobID != "publish-start" {
		t.Fatalf("publish.artifact output = %+v, err = %v", artifact, err)
	}
	invalidOffset, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "publish.log", Arguments: map[string]any{"job_id": "publish-start", "after": -1},
	})
	if err != nil || !invalidOffset.IsError {
		t.Fatalf("invalid log offset result = %+v, err = %v", invalidOffset, err)
	}
	requireStructuredToolError(t, invalidOffset, publishtarget.ErrorInvalidLogOffset, "")
	invalidLimit, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "publish.log", Arguments: map[string]any{"job_id": "publish-start", "limit_bytes": 262145},
	})
	if err != nil || !invalidLimit.IsError {
		t.Fatalf("invalid log limit result = %+v, err = %v", invalidLimit, err)
	}
	requireStructuredToolError(t, invalidLimit, publishtarget.ErrorInvalidArgument, "")

	service.startErr = &publishtarget.PublishError{Code: publishtarget.ErrorInvalidTarget, Message: "target is not configured"}
	invalidTarget, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.start", Arguments: map[string]any{
		"target_id": "missing", "artifact_path": "/tmp/app.zip",
		"artifact_sha256": strings.Repeat("a", 64), "version": "1.0.0",
	}})
	if err != nil || !invalidTarget.IsError {
		t.Fatalf("invalid target result = %+v, err = %v", invalidTarget, err)
	}
	requireStructuredToolError(t, invalidTarget, publishtarget.ErrorInvalidTarget, "")
	service.startErr = &publishtarget.PublishError{Code: publishtarget.ErrorIdempotencyConflict, Message: "request_id conflict"}
	conflict, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.start", Arguments: map[string]any{
		"target_id": "macos-developer-id", "artifact_path": "/tmp/app.zip",
		"artifact_sha256": strings.Repeat("a", 64), "version": "1.0.0", "request_id": "pipeline-conflict:publish",
	}})
	if err != nil || !conflict.IsError {
		t.Fatalf("idempotency conflict result = %+v, err = %v", conflict, err)
	}
	requireStructuredToolError(t, conflict, publishtarget.ErrorIdempotencyConflict, "")
	service.startErr = &publishtarget.PublishError{
		Code: publishtarget.ErrorPublishBusy, Message: "publish is running", ActiveJobID: "publish-active",
	}
	busy, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "publish.start", Arguments: map[string]any{
		"target_id": "macos-developer-id", "artifact_path": "/tmp/app.zip",
		"artifact_sha256": strings.Repeat("a", 64), "version": "1.0.0",
	}})
	if err != nil || !busy.IsError {
		t.Fatalf("publish busy result = %+v, err = %v", busy, err)
	}
	requireStructuredToolError(t, busy, publishtarget.ErrorPublishBusy, "publish-active")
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
