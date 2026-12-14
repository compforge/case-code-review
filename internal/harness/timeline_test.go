package harness

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/qiankunli/case-code-review/internal/recording/operation"
	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/telemetry"
)

func TestSessionTimelineJoinsConcurrentExecutionsAndRequests(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	history := recording.New(t.TempDir(), "main", "test", recording.SessionOptions{})
	ctx := history.Context(context.Background())
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			reviewCtx, finish := recording.Begin(ctx, "review.unit", operation.Attribute{Key: "unit_id", Value: fmt.Sprint(i)})
			client := &scriptedClient{responses: []*chat.LLMResponse{
				toolCallResponseID("same-call", "inspect", `{}`, nil),
				toolCallResponseID("same-done", "task_done", `{}`, nil),
			}}
			result, err := runExecution(reviewCtx, ExecutionSpec{
				ChatModel: client, Session: history, Scope: recording.Scope{ID: fmt.Sprint(i), Kind: "unit"},
				Messages: []chat.AgentMessage{msg.Text("user", "review")},
				ToolDefs: []llm.ToolDef{toolDef("inspect"), toolDef("task_done")}, MaxTurns: 2,
				ToolHandler: toolHandlerFunc(func(_ context.Context, request ToolRequest) (tool.TaskCheckpoint, bool) {
					if request.Tool.Name() != "inspect" {
						return tool.TaskCheckpoint{}, false
					}
					return tool.Of("ok"), true
				}),
			})
			if err == nil && result.State != OutcomeCompleted {
				err = fmt.Errorf("outcome %s", result.State)
			}
			finish(err)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		history.CloseScope(recording.Scope{ID: fmt.Sprint(i), Kind: "unit"}, recording.Debrief{Outcome: OutcomeCompleted})
	}
	history.Finalize()
	path, err := history.TranscriptPath()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	transcript, err := recording.ReadReview(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	snapshot := transcript.Journal
	byID := map[operation.ID]operation.Record{}
	counts := map[string]int{}
	for _, stage := range snapshot.Operations {
		byID[stage.ID] = stage
		counts[stage.Name]++
		if stage.Status == operation.Running {
			t.Errorf("unterminated stage: %+v", stage)
		}
	}
	if snapshot.ID != history.SessionID || snapshot.Status != operation.Succeeded {
		t.Fatalf("run = %+v", snapshot)
	}
	if counts["execution"] != 2 || counts["model.attempt"] != 4 || counts["llm.request"] != 0 || counts["http.request"] != 0 {
		t.Fatalf("stage counts = %v", counts)
	}
	for _, stage := range snapshot.Operations {
		if stage.ParentID != "" && stage.ParentID != snapshot.RootID {
			if _, ok := byID[stage.ParentID]; !ok {
				t.Errorf("orphan stage %+v", stage)
			}
		}
		if stage.Name == "llm.request" {
			parent := byID[stage.ParentID]
			if parent.Name != "model.attempt" || parent.StartedAt.After(stage.StartedAt) || parent.FinishedAt.Before(stage.FinishedAt) {
				t.Errorf("request escaped its physical model attempt: %+v / %+v", stage, parent)
			}
		}
	}
	// Assistant call IDs repeat across executions; namespacing prevents collisions.
	if counts["tool.execution"] != 4 || counts["tool.queue"] != 4 {
		t.Fatalf("tool stages collided: %v", counts)
	}
}

func TestExecutionTimelineUsesSourceTimeAndLeavesMissingEndIncomplete(t *testing.T) {
	id := t.Name()
	defer operation.Release(id)
	if err := operation.Start(id, "review"); err != nil {
		t.Fatal(err)
	}
	ctx, root := telemetry.BeginOperation(operation.NewContext(context.Background(), operation.Ref{ReviewID: id}), "execution", operation.WithID("exec"))
	r := &executionOperations{ctx: ctx, reviewID: id, id: "exec", runID: "exec", root: root, stages: map[operation.ID]operation.Handle{}, parents: map[string]operation.ID{}}
	start := time.Now().Add(-time.Second)
	r.observe(chat.Event{Type: chat.EventTurnStart, TurnIndex: 1, Timestamp: start})
	execution := chat.Execution{ID: "model-1", Kind: chat.ExecutionKindModel, TurnIndex: 1, Attempt: 1}
	r.observe(chat.Event{Type: chat.EventModelExecStart, Execution: &execution, Timestamp: start})
	r.observe(chat.Event{Type: chat.EventModelExecEnd, Execution: &execution, Timestamp: start.Add(20 * time.Millisecond)})
	r.finish(ExecutionResult{State: OutcomeCompleted}, nil)
	snapshot, err := operation.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range snapshot.Operations {
		switch stage.Name {
		case "model.attempt":
			if !stage.StartedAt.Equal(start) || stage.Duration(snapshot.CapturedAt) != 20*time.Millisecond {
				t.Fatalf("used observer clock: %+v", stage)
			}
		case "turn":
			if stage.Status != operation.Running {
				t.Fatal("invented missing turn completion")
			}
		case "execution":
			if string(stage.Attributes["incomplete_stages"]) != "1" || string(stage.Attributes["outcome"]) != `"completed"` {
				t.Fatalf("lost known outcome or incomplete children: %+v", stage.Attributes)
			}
			if stage.Status != operation.Succeeded {
				t.Fatal("missing observations changed the known execution result")
			}
		}
	}
}
