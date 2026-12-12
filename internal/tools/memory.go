package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Project memory is a durable, agent-managed notes file loaded into the system
// prompt on every run (see internal/instructions). It always lives at
// <project>/.metis-agent/MEMORY.md; the agent never picks the path, so the
// tool can never touch files outside the project.
const (
	memoryDirName  = ".metis-agent"
	memoryFileName = "MEMORY.md"
	// maxMemoryBytes caps the file; the oldest notes are trimmed when exceeded.
	maxMemoryBytes = 16 * 1024
)

// MemoryPath resolves the project memory file for a work directory. It is
// exported so frontends (TUI, REPL) can show or clear the file without
// duplicating the path layout.
func MemoryPath(workDir string) string {
	return filepath.Join(workDir, memoryDirName, memoryFileName)
}

// ReadMemoryFile returns the current memory content; a missing file reads as
// an empty string.
func ReadMemoryFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

// memoryApply computes the new memory content for one write action. It is
// shared by the handler and the approval preview so both agree on the result.
func memoryApply(current string, args map[string]any) (string, error) {
	action := strings.ToLower(strings.TrimSpace(str(args["action"])))
	if action == "" {
		action = "append"
	}
	var next string
	switch action {
	case "append":
		entry := strings.TrimSpace(str(args["content"]))
		if entry == "" {
			return "", fmt.Errorf("content is required for action %q", action)
		}
		date := time.Now().Format("2006-01-02")
		if strings.TrimSpace(current) == "" {
			next = "# Project memory\n\n## " + date + "\n" + entry + "\n"
		} else {
			next = strings.TrimRight(current, "\n") + "\n\n## " + date + "\n" + entry + "\n"
		}
	case "replace":
		oldText := str(args["old_text"])
		if strings.TrimSpace(oldText) == "" {
			return "", fmt.Errorf("old_text is required for action %q", action)
		}
		if !strings.Contains(current, oldText) {
			return "", fmt.Errorf("old_text was not found in the project memory")
		}
		next = strings.Replace(current, oldText, str(args["new_text"]), 1)
	default:
		return "", fmt.Errorf("unknown action %q (use append or replace)", action)
	}
	return trimMemory(next), nil
}

// trimMemory caps the file, dropping the oldest notes when it grows past the
// limit. New entries are appended, so trimming from the front keeps recent
// knowledge. The cut lands on a line boundary.
func trimMemory(next string) string {
	if len(next) <= maxMemoryBytes {
		return next
	}
	cut := len(next) - maxMemoryBytes
	if idx := strings.IndexByte(next[cut:], '\n'); idx >= 0 {
		cut += idx + 1
	}
	return "... (older notes trimmed) ...\n" + next[cut:]
}

// NewMemoryReadTool shows the project memory file.
func NewMemoryReadTool(workDir string) *Tool {
	return &Tool{
		Name:        "memory_read",
		Description: "Read the project memory: durable notes about this project that are loaded into the agent's prompt on every run.",
		Parameters:  objectSchema(map[string]any{}),
		Handler: func(context.Context, map[string]any) (string, error) {
			content := strings.TrimSpace(ReadMemoryFile(MemoryPath(workDir)))
			if content == "" {
				return "(project memory is empty: " + memoryDirName + "/" + memoryFileName + ")", nil
			}
			return content, nil
		},
	}
}

// NewMemoryWriteTool appends to or edits the project memory file.
func NewMemoryWriteTool(workDir string) *Tool {
	return &Tool{
		Name: "memory_write",
		Description: "Save durable project knowledge to the memory file (" + memoryDirName + "/" + memoryFileName +
			"), which is loaded into the prompt on every future run. Actions: append (add a dated entry), " +
			"replace (old_text -> new_text). Store lasting facts only: decisions, gotchas, conventions.",
		Parameters: objectSchema(map[string]any{
			"action":   propSchema{Type: "string", Description: "append (default) or replace."},
			"content":  propSchema{Type: "string", Description: "Entry text for action append."},
			"old_text": propSchema{Type: "string", Description: "Exact text to replace for action replace."},
			"new_text": propSchema{Type: "string", Description: "Replacement text for action replace."},
		}),
		Handler: func(_ context.Context, args map[string]any) (string, error) {
			p := MemoryPath(workDir)
			current := ReadMemoryFile(p)
			next, err := memoryApply(current, args)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return "", fmt.Errorf("create memory directory: %w", err)
			}
			if err := os.WriteFile(p, []byte(next), 0o644); err != nil {
				return "", fmt.Errorf("write memory: %w", err)
			}
			action := strings.ToLower(strings.TrimSpace(str(args["action"])))
			if action == "" {
				action = "append"
			}
			return fmt.Sprintf("ok: %s project memory (%d bytes)", action, len(next)), nil
		},
	}
}
