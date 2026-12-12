package tui

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"metis-agent/internal/agent"
	"metis-agent/internal/llm"
	"metis-agent/internal/tools"
)

func testModel() *Model {
	a := agent.New(agent.Config{})
	return newModel(a, Options{
		Model:  "Qwen3.8-27B",
		Server: "http://127.0.0.1:9931",
		Dir:    ".",
		Tools:  []string{"time", "file_read", "file_write"},
	})
}

func TestViewRendersChrome(t *testing.T) {
	m := testModel()
	m.input.Focus()
	m.layout()
	view := m.View()
	for _, want := range []string{"metis", "Qwen3.8-27B", "ready", "workspace"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q\n%s", want, view)
		}
	}
}

func TestResizeDoesNotPanic(t *testing.T) {
	m := testModel()
	for _, size := range []tea.WindowSizeMsg{
		{Width: 100, Height: 30},
		{Width: 40, Height: 12},
		{Width: 20, Height: 8},
	} {
		next, _ := m.Update(size)
		m = next.(*Model)
		_ = m.View()
	}
}

func TestErrorStatusStaysOnOneLine(t *testing.T) {
	m := testModel()
	m.addError(&llm.ClientError{Status: 404, ModelNotLoaded: true, Body: `model "x" is not loaded`})
	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != m.height {
		t.Fatalf("view has %d lines, want %d\n%s", len(lines), m.height, view)
	}
	if !strings.Contains(view, "MODEL NOT LOADED") {
		t.Errorf("error missing from view:\n%s", view)
	}
}

func TestFormatToolArgs(t *testing.T) {
	cases := []struct {
		tool, args, want string
	}{
		{"shell", `{"command":"go test ./...","cwd":"src"}`, "$ go test ./...  (in src)"},
		{"shell", `{"command":"echo hi"}`, "$ echo hi"},
		{"search", `{"pattern":"func main","include":"*.go"}`, "/func main/ (*.go)"},
		{"file_read", `{"path":"main.go"}`, "main.go"},
		{"time", `{}`, ""},
	}
	for _, c := range cases {
		if got := formatToolArgs(c.tool, c.args); got != c.want {
			t.Errorf("formatToolArgs(%q, %q) = %q, want %q", c.tool, c.args, got, c.want)
		}
	}
}

// TestSlashMenuListsAllCommands verifies that typing a bare slash opens the
// dropdown with every command visible, and that completing the selection
// rewrites the input to the chosen command.
func TestSlashMenuListsAllCommands(t *testing.T) {
	m := testModel()
	m.width, m.height = 100, 40
	m.input.SetValue("/")
	m.suggestDismissed = false

	sugg := m.suggestions()
	if len(sugg) != len(slashCommands) {
		t.Fatalf("suggestions for \"/\" = %d, want %d (all commands)", len(sugg), len(slashCommands))
	}
	if m.suggestionLimit() < len(slashCommands) {
		t.Fatalf("suggestionLimit() = %d, want all %d commands to fit", m.suggestionLimit(), len(slashCommands))
	}

	view := m.View()
	for _, c := range slashCommands {
		if !strings.Contains(view, c.name) {
			t.Errorf("slash menu does not show %q (all 12 expected)", c.name)
		}
	}
	if !strings.Contains(view, "choose") {
		t.Errorf("menu footer hint missing")
	}

	// Select "/reset" (third entry) and complete it.
	m.suggestSel = 2
	m.completeSuggestion(m.suggestions())
	if got := m.input.Value(); got != "/reset" {
		t.Errorf("completed input = %q, want %q", got, "/reset")
	}

	// Partial prefix narrows the list. (In the app, typing a new character
	// resets suggestDismissed in handleKey; simulate that here.)
	m.input.SetValue("/st")
	m.suggestDismissed = false
	if got := m.suggestions(); len(got) != 1 || got[0].name != "/status" {
		t.Fatalf("suggestions for \"/st\" = %v, want exactly [\"/status\"]", got)
	}
}

func TestTranscriptShowsEvents(t *testing.T) {
	m := testModel()
	m.Update(AgentEventMsg(agent.Event{Kind: agent.EventStep, Step: 1}))
	m.Update(AgentEventMsg(agent.Event{Kind: agent.EventText, Text: "thinking"}))
	m.Update(AgentEventMsg(agent.Event{
		Kind: agent.EventToolCall, Tool: "file_read", Args: `{"path":"a.txt"}`,
	}))
	m.Update(AgentEventMsg(agent.Event{
		Kind: agent.EventToolResult, Tool: "file_read", Result: "ok: hello",
	}))
	m.Update(AgentEventMsg(agent.Event{Kind: agent.EventStep, Step: 2}))
	m.Update(AgentEventMsg(agent.Event{Kind: agent.EventText, Text: "final answer"}))
	m.Update(AgentEventMsg(agent.Event{Kind: agent.EventDone, Text: "final answer"}))

	content := stripANSI(m.transcript())
	for _, want := range []string{"thinking", "file_read", "ok", "hello", "final answer", "metis"} {
		if !strings.Contains(content, want) {
			t.Errorf("transcript missing %q\n%s", want, content)
		}
	}
}

// blockingCompleter keeps a run in flight so the test can check that rendering
// never waits on the agent's run-wide mutex.
type blockingCompleter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingCompleter) Complete(ctx context.Context, _ []llm.Message, _ []llm.Tool, _ func(string)) (*llm.Completion, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return &llm.Completion{Content: "done"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestViewDoesNotBlockDuringRun(t *testing.T) {
	completer := &blockingCompleter{started: make(chan struct{}), release: make(chan struct{})}
	a := agent.New(agent.Config{
		LLM:      completer,
		Registry: tools.NewRegistry(t.TempDir()),
		MaxSteps: 1,
		Window:   32768,
	})
	m := newModel(a, Options{Model: "test-model", Dir: "."})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.Run(ctx, "hello")
	}()

	select {
	case <-completer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("model call did not start")
	}

	// Agent.Run holds its mutex for the whole run. Rendering must not touch
	// the agent in this state, or the UI loop deadlocks.
	m.running = true
	m.status = "thinking"
	viewCh := make(chan string, 1)
	go func() { viewCh <- m.View() }()
	select {
	case view := <-viewCh:
		if !strings.Contains(view, "thinking") {
			t.Errorf("view missing running status:\n%s", view)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("View blocked while a run was in flight")
	}

	close(completer.release)
	<-done
}

func TestMemoryCommandShowAndClear(t *testing.T) {
	dir := t.TempDir()
	a := agent.New(agent.Config{Registry: tools.NewRegistry(dir)})
	m := newModel(a, Options{Dir: dir})

	// Empty memory reports the path instead of failing.
	m.command("/memory")
	last := m.blocks[len(m.blocks)-1]
	if !strings.Contains(last.text, "empty") || !strings.Contains(last.text, "MEMORY.md") {
		t.Errorf("empty /memory = %q", last.text)
	}

	// Write a note through the memory tool, then show it.
	a.Registry().Execute(context.Background(), "memory_write", []byte(`{"action":"append","content":"Prefer sqlite."}`))
	m.command("/memory")
	last = m.blocks[len(m.blocks)-1]
	if !strings.Contains(last.text, "Prefer sqlite.") {
		t.Errorf("/memory missing the note:\n%s", last.text)
	}

	// Clear removes the file.
	m.command("/memory clear")
	last = m.blocks[len(m.blocks)-1]
	if !strings.Contains(last.text, "cleared") {
		t.Errorf("/memory clear = %q", last.text)
	}
	if _, err := os.Stat(tools.MemoryPath(dir)); !os.IsNotExist(err) {
		t.Errorf("memory file still present after clear: %v", err)
	}

	// Unknown subcommand shows usage.
	m.command("/memory frobnicate")
	last = m.blocks[len(m.blocks)-1]
	if !strings.Contains(last.text, "usage:") {
		t.Errorf("/memory frobnicate = %q", last.text)
	}
}
