package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryWriteAppendCreatesDatedEntry(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)

	out := reg.Execute(context.Background(), "memory_write", []byte(`{"action":"append","content":"Postgres 16 is the database."}`))
	if !strings.HasPrefix(out, "ok:") {
		t.Fatalf("append = %q, want ok", out)
	}
	p := filepath.Join(dir, ".metis-agent", "MEMORY.md")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read memory: %v", err)
	}
	s := string(b)
	if !strings.Contains(s, "# Project memory") {
		t.Errorf("memory missing header:\n%s", s)
	}
	if !strings.Contains(s, "Postgres 16 is the database.") {
		t.Errorf("memory missing entry:\n%s", s)
	}
	if !strings.Contains(s, time.Now().Format("2006-01-02")) {
		t.Errorf("memory missing date:\n%s", s)
	}

	// A second append keeps both notes.
	out = reg.Execute(context.Background(), "memory_write", []byte(`{"action":"append","content":"Go 1.27 is the toolchain."}`))
	if !strings.HasPrefix(out, "ok:") {
		t.Fatalf("second append = %q, want ok", out)
	}
	b, _ = os.ReadFile(p)
	s = string(b)
	if !strings.Contains(s, "Postgres 16") || !strings.Contains(s, "Go 1.27") {
		t.Errorf("second append lost an entry:\n%s", s)
	}
}

func TestMemoryWriteReplace(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)
	reg.Execute(context.Background(), "memory_write", []byte(`{"action":"append","content":"Uses SQLite."}`))

	out := reg.Execute(context.Background(), "memory_write", []byte(`{"action":"replace","old_text":"SQLite","new_text":"Postgres 16"}`))
	if !strings.HasPrefix(out, "ok:") {
		t.Fatalf("replace = %q, want ok", out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".metis-agent", "MEMORY.md"))
	if !strings.Contains(string(b), "Postgres 16") || strings.Contains(string(b), "SQLite") {
		t.Errorf("replace did not apply:\n%s", b)
	}

	out = reg.Execute(context.Background(), "memory_write", []byte(`{"action":"replace","old_text":"nope","new_text":"x"}`))
	if !strings.HasPrefix(out, "error:") {
		t.Errorf("replace with missing old_text = %q, want error", out)
	}
	out = reg.Execute(context.Background(), "memory_write", []byte(`{"action":"wipe"}`))
	if !strings.HasPrefix(out, "error:") {
		t.Errorf("unknown action = %q, want error", out)
	}
}

func TestMemoryReadEmptyAndFilled(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)
	out := reg.Execute(context.Background(), "memory_read", []byte(`{}`))
	if !strings.Contains(out, "empty") {
		t.Errorf("empty read = %q, want an empty notice", out)
	}
	reg.Execute(context.Background(), "memory_write", []byte(`{"action":"append","content":"kept"}`))
	out = reg.Execute(context.Background(), "memory_read", []byte(`{}`))
	if !strings.Contains(out, "kept") {
		t.Errorf("read = %q, want the stored note", out)
	}
}

func TestMemoryTrimKeepsRecentNotes(t *testing.T) {
	current := strings.Repeat("old note line\n", 2000) // well past the cap
	next, err := memoryApply(current, map[string]any{"action": "append", "content": strings.Repeat("x", 64)})
	if err != nil {
		t.Fatalf("memoryApply: %v", err)
	}
	if len(next) > maxMemoryBytes+64 {
		t.Errorf("trimmed memory = %d bytes, want at most %d+64", len(next), maxMemoryBytes)
	}
	if !strings.HasPrefix(next, "... (older notes trimmed) ...") {
		t.Error("trimmed memory lacks the trim marker")
	}
	if !strings.Contains(next, strings.Repeat("x", 64)) {
		t.Error("trim dropped the new entry")
	}
}

func TestMemoryWriteApproval(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	args := map[string]any{"action": "append", "content": "x"}
	if _, ok := reg.needApproval("memory_write", args); ok {
		t.Error("memory_write should not need approval by default (in-project)")
	}
	reg.SetApproveEdits(true)
	req, ok := reg.needApproval("memory_write", args)
	if !ok {
		t.Fatal("memory_write should need approval with approve-edits on")
	}
	if req.Summary == "" || req.Reason == "" {
		t.Errorf("approval request missing summary/reason: %+v", req)
	}
	if !strings.Contains(req.Preview, "+") {
		t.Errorf("preview should show the addition, got %q", req.Preview)
	}
}

func TestMemoryMutationPath(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)
	paths := reg.mutationPaths("memory_write", map[string]any{})
	if len(paths) != 1 || paths[0] != filepath.Join(dir, ".metis-agent", "MEMORY.md") {
		t.Errorf("mutationPaths(memory_write) = %v, want the memory file", paths)
	}
	if paths := reg.mutationPaths("memory_read", nil); len(paths) != 0 {
		t.Errorf("mutationPaths(memory_read) = %v, want none", paths)
	}
}
