package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"metis-agent/internal/llm"
	"metis-agent/internal/tools"
)

type fakeCompleter struct {
	responses []*llm.Completion
	errs      []error
	calls     int
	prompts   [][]llm.Message
}

func (f *fakeCompleter) Complete(_ context.Context, messages []llm.Message, _ []llm.Tool, onToken func(string)) (*llm.Completion, error) {
	cp := make([]llm.Message, len(messages))
	copy(cp, messages)
	f.prompts = append(f.prompts, cp)
	i := f.calls
	f.calls++
	if i < len(f.errs) && f.errs[i] != nil {
		return nil, f.errs[i]
	}
	if i >= len(f.responses) {
		return &llm.Completion{Content: "fallback"}, nil
	}
	r := f.responses[i]
	if onToken != nil && r.Content != "" {
		onToken(r.Content)
	}
	return r, nil
}

func newTestAgent(t *testing.T, fc *fakeCompleter, maxSteps int) (*Agent, *tools.Registry) {
	t.Helper()
	reg := tools.NewRegistry(t.TempDir())
	reg.Add(&tools.Tool{
		Name:        "echo",
		Description: "echo a value",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, map[string]any) (string, error) {
			return "tool-result", nil
		},
	})
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: maxSteps, Window: 32})
	return a, reg
}

func TestRunExecutesToolThenAnswers(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{
		{
			Content:   "checking",
			ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.ToolFunctionWire{Name: "echo", Arguments: `{"x":1}`}}},
		},
		{Content: "done"},
	}}
	a, _ := newTestAgent(t, fc, 5)

	var kinds []EventKind
	var text strings.Builder
	a.SetEventSink(func(ev Event) {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == EventText {
			text.WriteString(ev.Text)
		}
	})

	answer, err := a.Run(context.Background(), "do it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if answer != "done" {
		t.Errorf("answer = %q, want done", answer)
	}
	if got := text.String(); got != "checkingdone" {
		t.Errorf("streamed text = %q, want checkingdone", got)
	}
	want := []EventKind{EventStep, EventText, EventToolCall, EventToolResult, EventStep, EventText, EventDone}
	if len(kinds) != len(want) {
		t.Fatalf("events = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Errorf("event[%d] = %v, want %v", i, kinds[i], want[i])
		}
	}

	// The second prompt must contain the assistant tool call and its result.
	if len(fc.prompts) != 2 {
		t.Fatalf("model calls = %d, want 2", len(fc.prompts))
	}
	second := fc.prompts[1]
	var sawTool bool
	for _, msg := range second {
		if msg.Role == "tool" && msg.Content == "tool-result" && msg.ToolCallID == "c1" {
			sawTool = true
		}
	}
	if !sawTool {
		t.Errorf("tool result missing from follow-up prompt: %+v", second)
	}
}

func TestRunKeepsConversation(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{{Content: "first"}, {Content: "second"}}}
	a, _ := newTestAgent(t, fc, 3)

	if _, err := a.Run(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), "two"); err != nil {
		t.Fatal(err)
	}
	second := fc.prompts[1]
	var users []string
	for _, m := range second {
		if m.Role == "user" {
			users = append(users, m.Content)
		}
	}
	if len(users) != 2 || users[0] != "one" || users[1] != "two" {
		t.Errorf("users in second prompt = %v, want [one two]", users)
	}

	a.Reset()
	if _, err := a.Run(context.Background(), "three"); err != nil {
		t.Fatal(err)
	}
	for _, m := range fc.prompts[2] {
		if m.Role == "user" && m.Content == "one" {
			t.Error("history was not reset")
		}
	}
}

func TestRunMaxSteps(t *testing.T) {
	call := &llm.Completion{
		ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.ToolFunctionWire{Name: "echo", Arguments: `{}`}}},
	}
	fc := &fakeCompleter{responses: []*llm.Completion{call, call, call}}
	a, _ := newTestAgent(t, fc, 2)

	_, err := a.Run(context.Background(), "loop")
	if !errors.Is(err, ErrMaxSteps) {
		t.Fatalf("err = %v, want ErrMaxSteps", err)
	}
	if got := a.ExportHistory(); len(got) != 1 || got[0].Role != "user" || got[0].Content != "loop" {
		t.Errorf("history after max steps = %+v, want only the user turn", got)
	}
}

func TestRunKeepsFailedTurnForRetry(t *testing.T) {
	call := &llm.Completion{
		ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.ToolFunctionWire{Name: "echo", Arguments: `{}`}}},
	}
	fc := &fakeCompleter{
		responses: []*llm.Completion{call, {Content: "ok"}},
		errs:      []error{nil, errors.New("boom")},
	}
	a, _ := newTestAgent(t, fc, 3)

	if _, err := a.Run(context.Background(), "bad"); err == nil {
		t.Fatal("expected the first run to fail")
	}
	if got := a.ExportHistory(); len(got) != 1 || got[0].Role != "user" || got[0].Content != "bad" {
		t.Fatalf("history after failed run = %+v, want only the failed user turn", got)
	}
	// The failed attempt is kept so it is visible in the transcript and the
	// session can be resumed; the retry still runs normally.
	if _, err := a.Run(context.Background(), "good"); err != nil {
		t.Fatal(err)
	}
	var sawFailed bool
	for _, m := range fc.prompts[len(fc.prompts)-1] {
		if m.Role == "user" && m.Content == "bad" {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Error("expected the failed user turn to remain in history for retry")
	}
}

func TestRunErrorEvent(t *testing.T) {
	fc := &fakeCompleter{errs: []error{errors.New("boom")}}
	a, _ := newTestAgent(t, fc, 2)
	var got error
	a.SetEventSink(func(ev Event) {
		if ev.Kind == EventError {
			got = ev.Err
		}
	})
	if _, err := a.Run(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
	if got == nil || got.Error() != "boom" {
		t.Errorf("error event = %v, want boom", got)
	}
}

func TestRunCancelsToolContext(t *testing.T) {
	call := &llm.Completion{
		ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.ToolFunctionWire{Name: "block", Arguments: `{}`}}},
	}
	fc := &fakeCompleter{responses: []*llm.Completion{call, {Content: "unreachable"}}}
	reg := tools.NewRegistry(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sawDone bool
	reg.Add(&tools.Tool{
		Name:       "block",
		Parameters: map[string]any{"type": "object"},
		Handler: func(hctx context.Context, _ map[string]any) (string, error) {
			cancel()
			<-hctx.Done()
			sawDone = true
			return "", hctx.Err()
		},
	})
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: 5, Window: 16})

	if _, err := a.Run(ctx, "cancel it"); err == nil {
		t.Fatal("expected cancellation error")
	}
	if !sawDone {
		t.Fatal("tool handler did not observe cancellation")
	}
	if got := a.ExportHistory(); len(got) != 1 || got[0].Role != "user" || got[0].Content != "cancel it" {
		t.Errorf("history after cancellation = %+v, want only the user turn", got)
	}
}

// TestModeSwitchingChangesSystemPrompt verifies that the effective system
// prompt changes with the mode.
func TestModeSwitchingChangesSystemPrompt(t *testing.T) {
	a, _ := newTestAgent(t, &fakeCompleter{responses: nil}, 5)
	// General: base prompt only, no non-general mode tag.
	general := a.System()
	for _, tag := range []string{"PLANNER mode", "BUILDER mode", "DEBUGGER mode",
		"CYBERSECURITY mode", "SIMPLIFIER mode"} {
		if strings.Contains(general, tag) {
			t.Fatalf("general prompt contains non-general mode tag %q", tag)
		}
	}

	a.SetMode(ModePlanner)
	if !strings.Contains(a.System(), "PLANNER mode") {
		t.Fatalf("planner prompt missing 'PLANNER mode'")
	}

	a.SetMode(ModeBuilder)
	if !strings.Contains(a.System(), "BUILDER mode") {
		t.Fatalf("builder prompt missing 'BUILDER mode'")
	}

	a.SetMode(ModeDebugger)
	if !strings.Contains(a.System(), "DEBUGGER mode") {
		t.Fatalf("debugger prompt missing 'DEBUGGER mode'")
	}

	a.SetMode(ModeCybersecurity)
	if !strings.Contains(a.System(), "CYBERSECURITY mode") {
		t.Fatalf("cybersecurity prompt missing 'CYBERSECURITY mode'")
	}

	a.SetMode(ModeSimplifier)
	if !strings.Contains(a.System(), "SIMPLIFIER mode") {
		t.Fatalf("simplifier prompt missing 'SIMPLIFIER mode'")
	}

	// Out-of-range modes clamp to General (no mode tag).
	a.SetMode(Mode(99))
	for _, tag := range []string{"PLANNER mode", "BUILDER mode", "DEBUGGER mode",
		"CYBERSECURITY mode", "SIMPLIFIER mode"} {
		if strings.Contains(a.System(), tag) {
			t.Errorf("clamped mode should be general, but prompt contains %q", tag)
		}
	}
}

// TestModeNameAndDescription verifies the human-friendly helpers.
func TestModeNameAndDescription(t *testing.T) {
	if ModeName(ModeGeneral) != "General" {
		t.Errorf("ModeName(Generic) = %q, want General", ModeName(ModeGeneral))
	}
	if ModeName(ModeCybersecurity) != "Cybersecurity" {
		t.Errorf("ModeName(Cybersecurity) = %q, want Cybersecurity", ModeName(ModeCybersecurity))
	}
	if ModeName(Mode(42)) != "General" {
		t.Errorf("ModeName(out of range) = %q, want General", ModeName(Mode(42)))
	}
	d := ModeDescription(ModeDebugger)
	if d == "" {
		t.Fatalf("ModeDescription(Debugger) empty")
	}
}

// TestRunUsesModeSection verifies the mode section is actually sent to the
// model on every turn, not just reported via System().
func TestRunUsesModeSection(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{{Content: "ok"}}}
	a, _ := newTestAgent(t, fc, 3)
	a.SetMode(ModePlanner)
	a.Run(context.Background(), "hi")

	if len(fc.prompts) != 1 {
		t.Fatalf("model calls = %d, want 1", len(fc.prompts))
	}
	second := fc.prompts[0]
	var system string
	for _, msg := range second {
		if msg.Role == "system" {
			system = msg.Content
		}
	}
	if system == "" {
		t.Fatalf("no system message in prompt")
	}
	if !strings.Contains(system, "PLANNER mode") {
		t.Errorf("system prompt sent to model missing 'PLANNER mode': mode was not applied")
	}
}

// TestRunKeepsUserTurnOnModelError verifies that a failed model call leaves the
// user's message in history, so it can be retried and is visible when the
// session is saved. Any partial assistant/tool group from the failed run must
// be dropped, because servers reject an incomplete tool-call group.
func TestRunKeepsUserTurnOnModelError(t *testing.T) {
	fc := &fakeCompleter{errs: []error{errors.New("connection reset")}}
	a, _ := newTestAgent(t, fc, 3)

	if _, err := a.Run(context.Background(), "fix the bug"); err == nil {
		t.Fatal("expected the model error to surface")
	}
	hist := a.ExportHistory()
	if len(hist) != 1 || hist[0].Role != "user" || hist[0].Content != "fix the bug" {
		t.Fatalf("history after failure = %+v, want only the user turn", hist)
	}
}

// TestRunKeepsUserTurnOnCancel covers the cancelled-context path.
func TestRunKeepsUserTurnOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fc := &fakeCompleter{responses: []*llm.Completion{{Content: "never"}}}
	a, _ := newTestAgent(t, fc, 3)

	if _, err := a.Run(ctx, "long task"); err == nil {
		t.Fatal("expected cancellation")
	}
	hist := a.ExportHistory()
	if len(hist) != 1 || hist[0].Role != "user" {
		t.Fatalf("history after cancel = %+v, want only the user turn", hist)
	}
}

// TestRunDropsPartialToolGroupOnMaxSteps verifies that exhausting the budget
// keeps the user turn but removes the partial tool-call chain.
func TestRunDropsPartialToolGroupOnMaxSteps(t *testing.T) {
	call := &llm.Completion{
		ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.ToolFunctionWire{Name: "echo", Arguments: `{}`}}},
	}
	fc := &fakeCompleter{responses: []*llm.Completion{call, call}}
	a, _ := newTestAgent(t, fc, 2)

	if _, err := a.Run(context.Background(), "keep going"); !errors.Is(err, ErrMaxSteps) {
		t.Fatalf("err = %v, want ErrMaxSteps", err)
	}
	hist := a.ExportHistory()
	if len(hist) != 1 || hist[0].Role != "user" || hist[0].Content != "keep going" {
		t.Fatalf("history after max steps = %+v, want only the user turn", hist)
	}
}

// TestRunTracksServerUsage verifies that server-reported token usage feeds
// ContextInfo (exact prompt size) and the cumulative totals.
func TestRunTracksServerUsage(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{
		{Content: "ok", Usage: &llm.Usage{PromptTokens: 1500, CompletionTokens: 40, TotalTokens: 1540}},
	}}
	a, _ := newTestAgent(t, fc, 5)

	if _, err := a.Run(context.Background(), "hi"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	info := a.ContextInfo()
	if !info.Exact {
		t.Error("Exact = false, want true after server usage")
	}
	if info.PromptTokens != 1500 {
		t.Errorf("PromptTokens = %d, want 1500", info.PromptTokens)
	}
	if info.TotalPromptTokens != 1500 || info.TotalCompletionTokens != 40 {
		t.Errorf("totals = %d/%d, want 1500/40", info.TotalPromptTokens, info.TotalCompletionTokens)
	}

	a.Reset()
	info = a.ContextInfo()
	if info.Exact || info.TotalPromptTokens != 0 || info.TotalCompletionTokens != 0 {
		t.Errorf("usage not reset: %+v", info)
	}
}

// TestContextInfoFallsBackToEstimate verifies the estimate path when the
// server reports no usage.
func TestContextInfoFallsBackToEstimate(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{{Content: "ok"}}}
	a, _ := newTestAgent(t, fc, 5)
	if _, err := a.Run(context.Background(), "hi"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	info := a.ContextInfo()
	if info.Exact {
		t.Error("Exact = true, want false without server usage")
	}
	if info.PromptTokens <= 0 {
		t.Errorf("PromptTokens = %d, want a positive estimate", info.PromptTokens)
	}
}

// collectCompactEvents runs the agent and returns the EventCompact texts.
func runCollecting(t *testing.T, a *Agent, task string) ([]string, error) {
	t.Helper()
	var compacts []string
	a.SetEventSink(func(ev Event) {
		if ev.Kind == EventCompact {
			compacts = append(compacts, ev.Text)
		}
	})
	_, err := a.Run(context.Background(), task)
	return compacts, err
}

// TestAutoCompactMessageTrigger verifies that a history at or past the
// configured percent of the window is summarized before the run.
func TestAutoCompactMessageTrigger(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{
		{Content: "session summary"},
	}}
	reg := tools.NewRegistry(t.TempDir())
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: 5, Window: 4, AutoCompactPct: 50})
	a.LoadHistory([]llm.Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", Content: "two"},
		{Role: "user", Content: "three"},
		{Role: "assistant", Content: "four"},
	})

	compacts, err := runCollecting(t, a, "next task")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(compacts) != 1 || !strings.Contains(compacts[0], "messages") {
		t.Fatalf("compact events = %v, want one message-count reason", compacts)
	}
	// The summary call happened, and the main request continues from it.
	if fc.calls < 2 {
		t.Fatalf("model calls = %d, want summary + main request", fc.calls)
	}
	main := fc.prompts[1]
	if len(main) < 3 || !strings.Contains(main[1].Content, "session summary") {
		t.Errorf("main prompt does not continue from the summary: %+v", main)
	}
}

// TestAutoCompactTokenTrigger verifies the token-based trigger using the
// last server-reported prompt size.
func TestAutoCompactTokenTrigger(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{
		{Content: "first", Usage: &llm.Usage{PromptTokens: 900, CompletionTokens: 10, TotalTokens: 910}},
		{Content: "session summary"},
	}}
	reg := tools.NewRegistry(t.TempDir())
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: 5, Window: 64,
		AutoCompactPct: 80, MaxContextTokens: 1000})

	if _, err := a.Run(context.Background(), "task one"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	compacts, err := runCollecting(t, a, "task two")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(compacts) != 1 || !strings.Contains(compacts[0], "tokens") {
		t.Fatalf("compact events = %v, want one token-count reason", compacts)
	}
}

// TestAutoCompactBelowThresholdNoEvent verifies the trigger stays quiet under
// the threshold and when disabled.
func TestAutoCompactBelowThresholdNoEvent(t *testing.T) {
	fc := &fakeCompleter{responses: []*llm.Completion{{Content: "ok"}}}
	reg := tools.NewRegistry(t.TempDir())
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: 5, Window: 64, AutoCompactPct: 80})
	if _, err := a.Run(context.Background(), "small task"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	compacts, err := runCollecting(t, a, "another small task")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(compacts) != 0 {
		t.Errorf("compact events = %v, want none below threshold", compacts)
	}

	// Disabled: pct = 0 never compacts.
	fc2 := &fakeCompleter{responses: []*llm.Completion{{Content: "ok"}}}
	a2 := New(Config{LLM: fc2, Registry: tools.NewRegistry(t.TempDir()), System: "sys", MaxSteps: 5, Window: 2})
	a2.LoadHistory([]llm.Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", Content: "two"},
	})
	compacts, err = runCollecting(t, a2, "task")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(compacts) != 0 {
		t.Errorf("compact events = %v, want none when disabled", compacts)
	}
}

// TestAutoCompactFailureKeepsRunAlive verifies a failed summary does not fail
// the run: the event reports the skip and the task still completes.
func TestAutoCompactFailureKeepsRunAlive(t *testing.T) {
	fc := &fakeCompleter{
		// Slot 0 is the (failing) summary call; slot 1 answers the task.
		responses: []*llm.Completion{{Content: "unused"}, {Content: "final answer"}},
		errs:      []error{errors.New("summary server down")},
	}
	reg := tools.NewRegistry(t.TempDir())
	a := New(Config{LLM: fc, Registry: reg, System: "sys", MaxSteps: 5, Window: 2, AutoCompactPct: 50})
	a.LoadHistory([]llm.Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", Content: "two"},
	})

	var compacts []string
	a.SetEventSink(func(ev Event) {
		if ev.Kind == EventCompact {
			compacts = append(compacts, ev.Text)
		}
	})
	answer, err := a.Run(context.Background(), "task")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if answer != "final answer" {
		t.Errorf("answer = %q, want final answer", answer)
	}
	if len(compacts) != 2 || !strings.Contains(compacts[1], "skipped") {
		t.Errorf("compact events = %v, want reason + skipped", compacts)
	}
}
