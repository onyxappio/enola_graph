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

// A barrel that starts exporting a name itself takes its consumers away from
// the star that supplied it, in a delta as in a fresh analysis.
func TestUsesLinksExplicitExportDeltaEqualsCold(t *testing.T) {
	const star = "export * from './a';\n"
	dir := setupTSRepo(t, map[string]string{
		"src/lib.ts":  "export function fn() { return 1 }\n",
		"src/a.ts":    "export * as api from './lib';\n",
		"src/b.ts":    "export const api = { fn: () => 42 };\n",
		"src/both.ts": star,
		"src/use.ts":  "import { api } from './both';\nexport const useIt = api.fn();\n",
	})
	eng := testEngine(t, dir)
	sink := &graphstream.MemorySink{}
	opts := Options{StateDir: filepath.Join(dir, ".enola", "state"), AuthoritativeFiles: true}
	targets := func() map[string]bool {
		t.Helper()
		if _, err := Run(context.Background(), eng, dir, sink, opts); err != nil {
			t.Fatal(err)
		}
		c := applyGraph(t, sink)
		assertAppliedEqualsCold(t, c, coldConsumer(t, eng, dir))
		out := map[string]bool{}
		for _, e := range c.Edges[ownerKey("src/use.ts")] {
			if e.Resolution == graphstream.ResResolved {
				out[e.TargetName] = true
			}
		}
		return out
	}
	check := func(step string, fn, api bool) {
		t.Helper()
		if got := targets(); got["src.fn"] != fn || got["src.api"] != api {
			t.Fatalf("%s: want fn=%v api=%v, got %v", step, fn, api, got)
		}
	}
	check("star", true, false)
	writeFile(t, dir, "src/both.ts", star+"export { api } from './b';\n")
	check("explicit", false, true)
	writeFile(t, dir, "src/both.ts", star+"export { api } from 'some-package';\n")
	check("external", false, false)
	writeFile(t, dir, "src/both.ts", star)
	check("star again", true, false)
}

// The type and the value of a re-exported name follow edits behind a barrel.
func TestUsesLinksValueAndTypeApartDeltaEqualsCold(t *testing.T) {
	const apart = "import type { T } from './lib';\nconst T = 8;\nexport { T };\n"
	dir := setupTSRepo(t, map[string]string{
		"src/lib.ts": "export interface T { a: 1 }\nexport function fn() {}\n",
		"src/out.ts": apart,
		"src/bar.ts": "export * from './out';\n",
		"src/use.ts": "import { T } from './bar';\nexport type A = T;\n",
	})
	eng := testEngine(t, dir)
	sink := &graphstream.MemorySink{}
	opts := Options{StateDir: filepath.Join(dir, ".enola", "state"), AuthoritativeFiles: true}
	check := func(step, want string) {
		t.Helper()
		if _, err := Run(context.Background(), eng, dir, sink, opts); err != nil {
			t.Fatal(err)
		}
		c := applyGraph(t, sink)
		assertAppliedEqualsCold(t, c, coldConsumer(t, eng, dir))
		var got []string
		for _, e := range c.Edges[ownerKey("src/use.ts")] {
			if e.Kind == facts.RelUsesType && e.Resolution == graphstream.ResResolved {
				got = append(got, nodeByID(c, e.TargetID).File)
			}
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: type link to %v, want %s", step, got, want)
		}
	}
	check("apart", "src/lib.ts")
	writeFile(t, dir, "src/out.ts", "export type T = string;\n")
	check("local", "src/out.ts")
	writeFile(t, dir, "src/out.ts", apart)
	check("apart again", "src/lib.ts")
}
