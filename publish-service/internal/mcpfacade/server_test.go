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
	listRequest publishtarget.ListRequest
}

func (s *stubPublishService) Start(context.Context, publishtarget.StartRequest) (publishtarget.Job, error) {
	return publishtarget.Job{}, nil
}

func (s *stubPublishService) Status(context.Context, string) (publishtarget.Job, error) {
	return publishtarget.Job{}, nil
}

func (s *stubPublishService) Artifact(context.Context, string) (publishtarget.PublishedArtifact, error) {
	return publishtarget.PublishedArtifact{}, nil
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
		if tool.Name == "publish.list" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatalf("publish.list annotations = %+v", tool.Annotations)
			}
		}
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "publish.artifact,publish.list,publish.start,publish.status"; got != want {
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
}
