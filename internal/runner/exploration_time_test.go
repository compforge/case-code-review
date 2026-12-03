package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/compforge/agentgo"

	"github.com/qiankunli/case-code-review/internal/config/template"
	"github.com/qiankunli/case-code-review/internal/harness"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/unitreview"
	"github.com/qiankunli/case-code-review/internal/unit/change"
)

type timedReviewClient func(context.Context, agentgo.LLMRequest) (*agentgo.LLMResponse, error)

func (f timedReviewClient) Generate(ctx context.Context, messages []agentgo.Message, tools []agentgo.ToolSpec, opts ...agentgo.CallOption) (*agentgo.LLMResponse, error) {
	config := agentgo.ResolveCallConfig(
		opts)
	req := agentgo.LLMRequest{Messages: messages, Tools: tools, Config: &config}

	return f(ctx, req)
}

func waitReview(ctx context.Context, delay time.Duration) error {
	select {
	case <-time.After(delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func reviewText(text string) *agentgo.LLMResponse {
	return &agentgo.LLMResponse{Message: agentgo.Message{Role: agentgo.RoleAssistant, Content: []agentgo.ContentBlock{agentgo.TextBlock(text)}, StopReason: agentgo.StopReasonStop}}
}
func reviewCall(id, name string, arguments any) *agentgo.LLMResponse {
	data, _ := json.Marshal(arguments)
	return &agentgo.LLMResponse{Message: agentgo.Message{Role: agentgo.RoleAssistant, Content: append([]agentgo.ContentBlock{}, agentgo.ToolCallBlock(agentgo.ToolCall{ID: id,
		Name: name,
		Args: json.RawMessage(string(data))}),
	), StopReason: agentgo.StopReasonToolUse}}
}
func suspicion(id string) *agentgo.LLMResponse {
	return reviewCall(id, "submit_hypothesis", map[string]any{
		"path": "a.go", "existing_code": "_ = 0", "content": id,
		"trigger": id, "impact": id, "change_attribution": "changed assignment",
		"evidence": []string{"a.go:4"}, "uncertainty": "verify caller", "category": "bug", "severity": "high",
	})
}
func confirmed() *agentgo.LLMResponse {
	return reviewCall("assessment", "submit_assessment", map[string]any{
		"support": "supported", "severity": "medium", "attribution": "caused", "value": "actionable", "novelty": "new",
		"reason": "Unit diff proves the changed assignment", "evidence": []string{"a.go:4"},
	})
}
func timeoutRunner(t *testing.T, client agentgo.ChatModel) (*Runner, *recording.Review) {
	t.Helper()
	repo := t.TempDir()
	history := recording.New(repo, "main", "test", recording.SessionOptions{})
	tpl := template.Template{
		MainTask:             template.LlmConversation{Messages: []template.ChatMessage{{Role: "system", Content: "R1"}, {Role: "user", Content: "{{diff}}"}}},
		HypothesisReviewTask: &template.LlmConversation{Messages: []template.ChatMessage{{Role: "system", Content: "R2"}, {Role: "user", Content: "{{hypothesis}}"}}},
		MaxTokens:            100000, MaxToolRequestTimes: 30,
	}
	a := New(Args{RepoDir: repo, Session: history, ChatModel: client, MaxConcurrency: 1, ConcurrentTaskTimeout: 10,
		MainToolDefs: []llm.ToolDef{unitreview.HypothesisToolDef()}, Template: tpl})
	a.changes = []change.Change{goDiff("a.go", 1)}
	return a, history
}
func timeoutTranscript(t *testing.T, history *recording.Review) []map[string]any {
	t.Helper()
	history.Flush()
	path, err := history.TranscriptPath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

// +case:id=unit_budget_borrows_discovery_time,desc=`R1 ends after three minutes and R2 needs four more`,expect=`R2 completes past the nominal three-minute allocation before the shared Unit deadline; debrief follows Trial`
func TestUnitTimeoutLetsReview2UseUnusedDiscoveryTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r1Calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if req.Messages[0].TextContent() == "R2" {
				if err := waitReview(ctx, 4*time.Minute); err != nil {
					return nil, err
				}
				return confirmed(), nil
			}
			if r1Calls.Add(1) == 1 {
				if err := waitReview(ctx, 3*time.Minute); err != nil {
					return nil, err
				}
				return suspicion("first"), nil
			}
			return reviewText("done"), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		began := time.Now()
		findings, err := a.dispatchUnits(history.Context(context.Background()))
		if err != nil || len(findings) != 1 {
			t.Fatalf("findings=%v err=%v", findings, err)
		}
		if elapsed := time.Since(began); elapsed != 7*time.Minute {
			t.Fatalf("elapsed=%v", elapsed)
		}
		var trialSeq, debriefSeq float64
		for _, record := range timeoutTranscript(t, history) {
			if record["artifact_kind"] == "trial_decision" {
				trialSeq = record["seq"].(float64)
			}
			if record["type"] == "debrief" {
				debriefSeq = record["seq"].(float64)
				if record["outcome"] != "completed" {
					t.Fatalf("debrief=%v", record)
				}
			}
		}
		if trialSeq == 0 || debriefSeq <= trialSeq {
			t.Fatalf("Trial=%v debrief=%v", trialSeq, debriefSeq)
		}

		// One Unit Job includes both model loops and Trial, even before Review closes.
		path, _ := history.TranscriptPath()
		journal, err := recording.ReadJournal(path)
		if err != nil {
			t.Fatal(err)
		}
		jobs := journal.Jobs()
		if len(jobs) != 1 {
			t.Fatalf("jobs=%v", jobs)
		}
		job, err := recording.ReadJob(path, jobs[0].ID, SessionCodecOptions()...)
		if err != nil || job.Status != "completed" || len(job.Issues) > 0 {
			t.Fatalf("job status=%s issues=%v error=%v", job.Status, job.Issues, err)
		}
		raw, err := json.Marshal(job)
		if err != nil {
			t.Fatal(err)
		}
		for _, fact := range []string{`"operation":"review.unit"`, `"operation":"review.hypothesis"`, `"operation":"trial.finalize"`, `"kind":"model_call"`, `"kind":"tool_call"`, `"type":"finding"`} {
			if !strings.Contains(string(raw), fact) {
				t.Fatalf("Unit Job missing %s", fact)
			}
		}
	})
}

// +case:id=review2_wrapup_recovery_hard_deadline,desc=`R2 retains one Assessment then both exploration and wrap-up calls expire`,expect=`one recovery uses the remaining Unit budget and the accepted Finding survives with timeout status`
func TestExplorationDeadlineRetainsAssessmentAndMarksRemainingReviewIncomplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r1Calls, r2Calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if req.Messages[0].TextContent() == "R2" {
				delay := 2 * time.Minute
				if r2Calls.Add(1) > 1 {
					delay = 20 * time.Minute
				}
				if err := waitReview(ctx, delay); err != nil {
					return nil, err
				}
				return confirmed(), nil
			}
			switch r1Calls.Add(1) {
			case 1:
				if err := waitReview(ctx, time.Minute); err != nil {
					return nil, err
				}
				return suspicion("first"), nil
			case 2:
				return suspicion("second"), nil
			default:
				return reviewText("done"), nil
			}
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		began := time.Now()
		findings, err := a.dispatchUnits(history.Context(context.Background()))
		if err != nil || len(findings) != 1 {
			t.Fatalf("accepted Finding lost: %v %v", findings, err)
		}
		// R1 finished at one minute. R2 explores for 85% of the remaining
		// interval ending at 9m58s. The exploration call expires at 8m37.3s;
		// one wrap-up call uses the remainder and must stop at the hard boundary.
		if elapsed := time.Since(began); elapsed != 9*time.Minute+58*time.Second {
			t.Fatalf("wrong wrap-up hard deadline: %v", elapsed)
		}
		assessments, resumed, incomplete := 0, 0, false
		for _, record := range timeoutTranscript(t, history) {
			if record["artifact_kind"] == "review_assessment" {
				assessments++
			}
			if record["artifact_kind"] == "execution_wrap_up_resumed" {
				resumed++
			}
			if record["type"] == "debrief" {
				incomplete = record["outcome"] == harness.OutcomeTimeout
			}
		}
		if !incomplete || assessments != 1 || resumed != 1 || r2Calls.Load() != 3 {
			t.Fatalf("incomplete=%v assessments=%d resumed=%d calls=%d", incomplete, assessments, resumed, r2Calls.Load())
		}
		unassessedWarnings := 0
		for _, warning := range a.Warnings() {
			if warning.Type == "hypothesis_unassessed" {
				unassessedWarnings++
			}
		}
		if unassessedWarnings != 1 {
			t.Fatalf("unassessed warnings = %d, want one per hypothesis", unassessedWarnings)
		}
		history.Finalize()
		completion := history.Completion()
		if completion.Status != "partial" || len(completion.Units) != 1 || len(completion.Units[0].Unassessed) != 1 {
			t.Fatalf("partial Finding lost completion evidence: %+v", completion)
		}
	})
}

func TestUnitTimeoutIncludesPlanAndBoundsWrapUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		var reminders atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			n := calls.Add(1)
			if n == 1 {
				if err := waitReview(ctx, 6*time.Minute); err != nil {
					return nil, err
				}
				return reviewText("plan"), nil
			}
			for _, message := range req.Messages {
				if strings.Contains(message.TextContent(), "BUDGET NEARLY EXHAUSTED") {
					reminders.Add(1)
				}
			}
			if err := waitReview(ctx, 20*time.Minute); err != nil {
				return nil, err
			}
			return reviewText("done"), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		a.args.Template.PlanTask = &template.LlmConversation{Messages: []template.ChatMessage{{Role: "user", Content: "plan"}}}
		began := time.Now()
		_, err := a.dispatchUnits(history.Context(context.Background()))
		if err == nil || calls.Load() != 2 || reminders.Load() != 1 {
			t.Fatalf("calls=%d wrapups=%d err=%v", calls.Load(), reminders.Load(), err)
		}
		if elapsed := time.Since(began); elapsed < 6*time.Minute || elapsed >= 7*time.Minute {
			t.Fatalf("R1 deadline not enforced: %v", elapsed)
		}
	})
}

func TestReview1SlotReleasedWhileReview2StillRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r1Calls atomic.Int32
		r2Started := make(chan struct{})
		secondUnit := make(chan struct{})
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if req.Messages[0].TextContent() == "R2" {
				close(r2Started)
				<-secondUnit
				return confirmed(), nil
			}
			switch r1Calls.Add(1) {
			case 1:
				return suspicion("first"), nil
			case 2:
				<-r2Started
				return reviewText("done"), nil
			default:
				close(secondUnit)
				return reviewText("done"), nil
			}
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		a.changes = append(a.changes, goDiff("b.go", 1))
		findings, err := a.dispatchUnits(history.Context(context.Background()))
		if err != nil || len(findings) != 1 {
			t.Fatalf("%v %v", findings, err)
		}
	})
}

func TestAsyncHypothesisResolutionStaysInsideUnitLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r1Calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if req.Messages[0].TextContent() == "R2" {
				if err := waitReview(ctx, 4*time.Minute); err != nil {
					return nil, err
				}
				return confirmed(), nil
			}
			if r1Calls.Add(1) == 1 {
				return suspicion("async"), nil
			}
			return reviewText("done"), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		pool := harness.NewWorkerPool(1)
		occupied := make(chan struct{})
		pool.Submit(func() error { close(occupied); time.Sleep(time.Minute); return nil })
		<-occupied
		a.args.WorkerPool = pool
		a.hypothesisHook.WorkerPool = pool
		began := time.Now()
		findings, err := a.dispatchUnits(history.Context(context.Background()))
		if err != nil || len(findings) != 1 {
			t.Fatalf("late candidate lost: %v %v", findings, err)
		}
		if elapsed := time.Since(began); elapsed != 5*time.Minute {
			t.Fatalf("elapsed=%v", elapsed)
		}
		for _, record := range timeoutTranscript(t, history) {
			if record["type"] == "debrief" && record["outcome"] != "completed" {
				t.Fatalf("debrief=%v", record)
			}
		}
	})
}

func TestWaitingUnitStartsItsOwnClockAfterDiscoverySlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, _ agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			deadline, ok := ctx.Deadline()
			// Each newly admitted Unit receives its own 5m55.81s exploration
			// interval (70% of 9m58s, then 85% exploration).
			if !ok || time.Until(deadline) != 355810*time.Millisecond {
				t.Errorf("Unit did not receive a fresh exploration deadline: %s", time.Until(deadline))
			}
			if calls.Add(1) == 1 {
				if err := waitReview(ctx, 5*time.Minute); err != nil {
					return nil, err
				}
			}
			return reviewText("done"), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		a.changes = append(a.changes, goDiff("b.go", 1))
		if _, err := a.dispatchUnits(history.Context(context.Background())); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls=%d", calls.Load())
		}
	})
}

// +case:id=unit_budget_cancels_resolution_queue,desc=`Another Unit occupies the relocation worker past this Unit deadline`,expect=`Queued anchoring retires on its own deadline, preserving the accepted hypothesis and closing the Unit`
func TestUnitTimeoutDoesNotWaitForAnotherUnitsResolutionWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r1Calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if req.Messages[0].TextContent() == "R2" {
				return confirmed(), nil
			}
			if r1Calls.Add(1) == 1 {
				return suspicion("queued"), nil
			}
			return reviewText("done"), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		pool := harness.NewWorkerPool(1)
		occupied, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		pool.Submit(func() error { close(occupied); <-release; return nil })
		<-occupied
		a.args.WorkerPool, a.hypothesisHook.WorkerPool = pool, pool
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			findings, err := a.dispatchUnits(history.Context(context.Background()))
			if err != nil || len(findings) != 1 {
				t.Errorf("accepted hypothesis lost: %v %v", findings, err)
			}
		}()
		time.Sleep(11 * time.Minute)
		synctest.Wait()
		closed := false
		for _, record := range timeoutTranscript(t, history) {
			if record["type"] == "debrief" {
				closed = record["outcome"] == "timeout"
			}
		}
		if !closed {
			t.Error("Unit completion waited for another Unit's worker")
		}
		unblock()
		<-finished
	})
}

// +case:id=unit_failure_reported_once,desc=`R1 returns a provider error`,expect=`the pipeline emits exactly one unit_incomplete with the original reason and retains failure status`
func TestUnitFailureReportedOnce(t *testing.T) {
	client := timedReviewClient(func(context.Context, agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
		return nil, errors.New("provider unavailable")
	})
	a, history := timeoutRunner(t, client)
	defer history.Finalize()
	_, err := a.dispatchUnits(history.Context(context.Background()))
	if err == nil {
		t.Fatal("failed review reported success")
	}
	var incomplete []Warning
	for _, warning := range a.Warnings() {
		if warning.Type == "unit_incomplete" {
			incomplete = append(incomplete, warning)
		}
	}
	if len(incomplete) != 1 || incomplete[0].File != "a.go" || !strings.Contains(incomplete[0].Message, "provider unavailable") {
		t.Fatalf("warnings=%+v", incomplete)
	}
}

// +case:id=review1_exploration_timeout_recovers,desc=`a model request reaches the R1 exploration boundary with time left for delivery`,expect=`one wrap-up completes the Unit without an incomplete warning`
func TestReview1ExplorationTimeoutCompletesWithoutWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := timedReviewClient(func(ctx context.Context, req agentgo.LLMRequest) (*agentgo.LLMResponse, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return reviewText("No remaining supported defect."), nil
		})
		a, history := timeoutRunner(t, client)
		defer history.Finalize()
		_, err := a.dispatchUnits(history.Context(context.Background()))
		if err != nil || calls.Load() != 2 {
			t.Fatalf("calls=%d err=%v", calls.Load(), err)
		}
		for _, warning := range a.Warnings() {
			if warning.Type == "unit_incomplete" {
				t.Fatalf("recovered review reported incomplete: %+v", warning)
			}
		}
		found := false
		for _, record := range timeoutTranscript(t, history) {
			if record["type"] == "debrief" {
				found = true
				if record["outcome"] != "completed" {
					t.Fatalf("debrief=%v", record)
				}
			}
		}
		if !found {
			t.Fatal("missing debrief")
		}
		history.Finalize()
		path, _ := history.TranscriptPath()
		transcript, readErr := recording.ReadReview(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if gaps := transcript.IncompleteReasons(); len(gaps) != 0 {
			t.Fatalf("recovered Unit lost recording: %v", gaps)
		}
	})
}

func (f timedReviewClient) SupportsTools() bool { return true }
func (f timedReviewClient) GenerateStream(ctx context.Context, messages []agentgo.Message, tools []agentgo.ToolSpec, opts ...agentgo.CallOption) (<-chan agentgo.StreamEvent, error) {
	return llm.CompletionStream(ctx, func() (*agentgo.LLMResponse, error) { return f.Generate(ctx, messages, tools, opts...) })
}
