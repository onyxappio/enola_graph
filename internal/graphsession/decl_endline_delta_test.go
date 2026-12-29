package graphsession

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/enola-labs/enola/internal/graphstream"
)

// A body-only edit now moves the declaration's end_line, so the file is
// republished with the new span, keeps its node ids and matches a cold run.
func TestDeclarationEndLinesBodyEditDelta(t *testing.T) {
	dir := setupTSRepo(t, map[string]string{
		"a.ts": "export function value() {\n  return 1;\n}\n",
		"b.ts": "export function other() {\n  return 2;\n}\n",
	})
	eng := testEngine(t, dir)
	state := filepath.Join(dir, ".enola", "graphstate")
	cons := NewConsumer()
	first := &graphstream.MemorySink{}
	if _, err := Run(context.Background(), eng, dir, first, Options{StateDir: state}); err != nil {
		t.Fatal(err)
	}
	applyRun(t, cons, first)
	before := endLinesByID(cons, "a.ts", "value")

	if err := os.WriteFile(filepath.Join(dir, "a.ts"), []byte("export function value() {\n  // why\n  return 1;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := &graphstream.MemorySink{}
	res, err := Run(context.Background(), eng, dir, second, Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	if res.ParsedFiles != 1 {
		t.Fatalf("parsed = %d, want 1", res.ParsedFiles)
	}
	applyRun(t, cons, second)
	after := endLinesByID(cons, "a.ts", "value")
	if len(before) != 1 || len(after) != 1 {
		t.Fatalf("value nodes before=%v after=%v", before, after)
	}
	for id, end := range before {
		if end != 3 || after[id] != 4 {
			t.Fatalf("end_line %d -> %d for the same id, want 3 -> 4", end, after[id])
		}
	}

	cold := NewConsumer()
	coldSink := &graphstream.MemorySink{}
	if _, err := Run(context.Background(), eng, dir, coldSink, Options{StateDir: filepath.Join(dir, ".enola", "cold"), ForceInitial: true}); err != nil {
		t.Fatal(err)
	}
	applyRun(t, cold, coldSink)
	assertAppliedEqualsCold(t, cons, cold)
}

func endLinesByID(c *Consumer, file, suffix string) map[string]int {
	out := map[string]int{}
	for _, n := range c.Owners[ownerKey(file)] {
		if n.Name == "."+"."+suffix || n.Name == "."+suffix || n.Name == suffix {
			out[n.ID] = n.EndLine
		}
	}
	return out
}
