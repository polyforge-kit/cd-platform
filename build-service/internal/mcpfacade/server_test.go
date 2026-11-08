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
	listRequest buildtarget.ListRequest
}

func (s *stubBuildService) Start(context.Context, string, string) (buildtarget.Job, error) {
	return buildtarget.Job{}, nil
}

func (s *stubBuildService) Status(context.Context, string) (buildtarget.Job, error) {
	return buildtarget.Job{}, nil
}

func (s *stubBuildService) Artifact(context.Context, string) (buildtarget.Artifact, error) {
	return buildtarget.Artifact{}, nil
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
		if tool.Name == "build.list" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatalf("build.list annotations = %+v", tool.Annotations)
			}
		}
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "build.artifact,build.list,build.start,build.status"; got != want {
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
}
