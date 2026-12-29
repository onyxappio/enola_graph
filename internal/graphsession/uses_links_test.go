package graphsession

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/enola-labs/enola/internal/facts"
	"github.com/enola-labs/enola/internal/graphstream"
)

func TestEncodeOwnerMissingUseTargetFileDoesNotFallBack(t *testing.T) {
	sibling := facts.Fact{Kind: facts.KindSymbol, Name: "src.Local", File: "src/sibling.ts", Repo: "r"}
	for _, kind := range []string{facts.RelUsesType, facts.RelUsesValue} {
		from := facts.Fact{
			Kind: facts.KindSymbol, Name: "src.make", File: "src/use.ts", Repo: "r",
			Relations: []facts.Relation{{Kind: kind, Target: "src.Local", TargetFile: "src/missing.ts"}},
		}
		_, edges := encodeOwner(ownerOutput{Owner: ownerOf(from), Facts: []facts.Fact{from}}, buildIndex([]facts.Fact{sibling, from}), false)
		if len(edges) != 1 || edges[0].Resolution != graphstream.ResUnresolved || edges[0].TargetID != "" {
			t.Fatalf("%s: missing proven target must not bind a same-name sibling: %+v", kind, edges)
		}
	}
}

// Element links follow their target through edits, and every delta equals a
// fresh analysis.
func TestUsesLinksDeltaEqualsCold(t *testing.T) {
	const lib = "export interface User { id: string }\nexport const LIMIT = 1\n"
	dir := setupTSRepo(t, map[string]string{
		"src/lib.ts": lib,
		"src/use.ts": `import { User, LIMIT } from './lib';
export function take(u: User) { return LIMIT; }
register(LIMIT);
`,
	})
	eng := testEngine(t, dir)
	sink := &graphstream.MemorySink{}
	opts := Options{StateDir: filepath.Join(dir, ".enola", "state"), AuthoritativeFiles: true}
	run := func() *Consumer {
		t.Helper()
		if _, err := Run(context.Background(), eng, dir, sink, opts); err != nil {
			t.Fatal(err)
		}
		return applyGraph(t, sink)
	}
	link := func(c *Consumer, from, kind, target string) graphstream.Edge {
		t.Helper()
		for _, e := range c.Edges[ownerKey("src/use.ts")] {
			if e.Kind == kind && e.TargetName == target && nodeByID(c, e.FromID).Name == from {
				return e
			}
		}
		t.Fatalf("no %s -%s-> %s", from, kind, target)
		return graphstream.Edge{}
	}
	resolved := func(c *Consumer, want string) {
		t.Helper()
		for _, e := range []graphstream.Edge{
			link(c, "src.take", facts.RelUsesType, "src.User"),
			link(c, "src.take", facts.RelUsesValue, "src.LIMIT"),
			link(c, "src/use.ts", facts.RelUsesValue, "src.LIMIT"),
		} {
			if e.Resolution != want {
				t.Fatalf("%s %s: resolution %s, want %s", e.Kind, e.TargetName, e.Resolution, want)
			}
		}
	}
	resolved(run(), graphstream.ResResolved)

	writeFile(t, dir, "src/lib.ts", "export const other = 1\n")
	gone := run()
	resolved(gone, graphstream.ResUnresolved)

	writeFile(t, dir, "src/lib.ts", lib)
	back := run()
	resolved(back, graphstream.ResResolved)
	assertAppliedEqualsCold(t, back, coldConsumer(t, eng, dir))
}
