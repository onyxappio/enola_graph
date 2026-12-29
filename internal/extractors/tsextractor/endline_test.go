package tsextractor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	sitter "github.com/tree-sitter/go-tree-sitter"
	typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"

	"github.com/enola-labs/enola/internal/facts"
)

// spans lists every symbol of file as name -> {line, end_line}.
func spans(ff []facts.Fact, file string) map[string][2]int {
	out := map[string][2]int{}
	for _, f := range ff {
		if f.Kind == facts.KindSymbol && f.File == file {
			out[f.Name] = [2]int{f.Line, f.EndLine}
		}
	}
	return out
}

func checkSpans(t *testing.T, got, want map[string][2]int) {
	t.Helper()
	for name, w := range want {
		if g, ok := got[name]; !ok {
			t.Errorf("%s: missing; have %v", name, got)
		} else if g != w {
			t.Errorf("%s: line..end = %v, want %v", name, g, w)
		}
	}
}

func TestExtract_DeclarationEndLines(t *testing.T) {
	src := strings.Join([]string{
		"export function outer(a: number) {",      // 1
		"  function inner() {",                    // 2
		"    return a",                            // 3
		"  }",                                     // 4
		"  return inner()",                        // 5
		"} // trailing",                           // 6
		"// after the closing brace",              // 7
		"export const one = (x: number) => x + 1", // 8
		"// no semicolon above",                   // 9
		"export const tmpl = () => `",             // 10
		"}",                                       // 11
		"${one(1)} {",                             // 12
		"`;",                                      // 13
		"export function over(a: string): void",   // 14
		"export function over(a: number): void",   // 15
		"export function over(a: unknown) {",      // 16
		"}",                                       // 17
		"@Injectable()",                           // 18
		"export class Svc {",                      // 19
		"  @Log({",                                // 20
		"    level: 1,",                           // 21
		"  })",                                    // 22
		"  run(): void {",                         // 23
		"  }",                                     // 24
		"  get size() {",                          // 25
		"    return 1",                            // 26
		"  }",                                     // 27
		"  set size(v: number) {}",                // 28
		"  handler = () => {",                     // 29
		"  };",                                    // 30
		"  constructor(",                          // 31
		"    private readonly max: number,",       // 32
		"  ) {}",                                  // 33
		"}",                                       // 34
		"export interface Shape {",                // 35
		"  a: string",                             // 36
		"}",                                       // 37
		"export type Pair = {",                    // 38
		"  a: string",                             // 39
		"}",                                       // 40
		"export enum Color {",                     // 41
		"  Red,",                                  // 42
		"}",                                       // 43
		"export const obj = {",                    // 44
		"  a: 1,",                                 // 45
		"}",                                       // 46
		"export const first = 1,",                 // 47
		"  second = [",                            // 48
		"    2,",                                  // 49
		"  ]",                                     // 50
		"export const { left, right } = {",        // 51
		"  left: 1, right: 2,",                    // 52
		"}",                                       // 53
		"export const wrapped = function named() {", // 54
		"}", // 55
		"",
	}, "\n")
	view := strings.Join([]string{
		"import { memo } from 'react'",     // 1
		"export const View = memo(() => (", // 2
		"  <div>{`}`}</div>",               // 3
		"))",                               // 4
		"export default function () {",     // 5
		"  return <View />",                // 6
		"}",                                // 7
		"",
	}, "\n")
	cjs := "exports.index = function (req, res) {\n  res.end()\n}\n// tail\n"

	ff := extractAll(t, map[string]string{"src/a.ts": src, "src/screen.tsx": view, "src/c.js": cjs}, false)
	got := spans(ff, "src/a.ts")
	checkSpans(t, got, map[string][2]int{
		"src.outer":       {1, 6},
		"src.one":         {8, 8},
		"src.tmpl":        {10, 13},
		"src.over":        {16, 17},
		"src.Svc":         {19, 34},
		"src.Svc.run":     {23, 24},
		"src.Svc.size":    {28, 28},
		"src.Svc.handler": {29, 30},
		"src.Svc.max":     {32, 32},
		"src.Shape":       {35, 37},
		"src.Pair":        {38, 40},
		"src.Color":       {41, 43},
		"src.obj":         {44, 46},
		"src.first":       {47, 47},
		"src.second":      {47, 50},
		"src.left":        {51, 53},
		"src.wrapped":     {54, 55},
	})
	if _, nested := got["src.inner"]; nested {
		t.Errorf("nested function gained a fact: end lines must not add symbols")
	}
	// The getter and setter share one identity; each keeps its own span.
	var accessors [][2]int
	for _, f := range ff {
		if f.Name == "src.Svc.size" {
			accessors = append(accessors, [2]int{f.Line, f.EndLine})
		}
	}
	if len(accessors) != 2 || accessors[0] != [2]int{25, 27} || accessors[1] != [2]int{28, 28} {
		t.Errorf("accessor spans = %v, want [25 27] and [28 28]", accessors)
	}
	checkSpans(t, spans(ff, "src/screen.tsx"), map[string][2]int{"src.View": {2, 4}})
	checkSpans(t, spans(ff, "src/c.js"), map[string][2]int{"src.index": {1, 3}})
}

func TestExtract_DeclarationEndLinesUncertain(t *testing.T) {
	ff := extractAll(t, map[string]string{
		"src/a.ts": "export function ok() {\n}\nexport function broken() {\n  const = ;\n}\n",
		"src/b.ts": "export function stray() {\n} }\n",
		"src/c.ts": "export function unclosed() {\n  return 1\n",
	}, false)
	checkSpans(t, spans(ff, "src/a.ts"), map[string][2]int{"src.ok": {1, 2}})
	for _, f := range ff {
		switch f.Name {
		case "src.broken", "src.stray", "src.unclosed":
			if f.EndLine != 0 {
				t.Errorf("%s: end_line = %d on unparsed source, want none", f.Name, f.EndLine)
			}
		}
	}
}

func TestExtract_DeclarationEndLinesSFCOffset(t *testing.T) {
	ff := extractAll(t, map[string]string{
		"src/a.vue":    "<template>\n  <div/>\n</template>\n<script setup lang=\"ts\">\nfunction go() {\n  return 1\n}\n</script>\n",
		"src/b.svelte": "<div/>\n<script lang=\"ts\">\nfunction go2() {\n}\n</script>\n",
	}, false)
	checkSpans(t, spans(ff, "src/a.vue"), map[string][2]int{"src.go": {5, 7}})
	checkSpans(t, spans(ff, "src/b.svelte"), map[string][2]int{"src.go2": {3, 4}})
}

// An overlay outside a TypeScript declaration's span bound to it before the span
// was recorded; recording it must not move or drop the edge.
func TestDeclarationEndLinesKeepOverlayBinding(t *testing.T) {
	base := []facts.Fact{{Kind: facts.KindSymbol, Name: "src.f", File: "src/a.ts", Line: 1, EndLine: 5,
		Props: map[string]any{"language": "typescript"}}}
	overlay := facts.Fact{Kind: facts.KindSymbol, Name: "f", File: "src/a.ts", Line: 20,
		Relations: []facts.Relation{{Kind: facts.RelFSMDispatches, Target: "event"}}}
	merged := mergeFSMFacts(base, []facts.Fact{overlay})
	if len(merged) != 1 || len(merged[0].Relations) != 1 {
		t.Fatalf("overlay binding changed: %+v", merged)
	}
}

// The listed grammar gaps on valid TypeScript do not cost a declaration its end.
func TestExtract_DeclarationEndLinesRecovered(t *testing.T) {
	src := strings.Join([]string{
		"export function load() {",      // 1
		"  return sql<Row[]>`select 1`", // 2
		"}",                             // 3
		"export async function page({",  // 4
		"  id,",                         // 5
		"}: { id?: import('x').Box<import('x').Id> }) {", // 6
		"  const rows = await tx<{ a: string }[]>`",      // 7
		"    select a",                          // 8
		"  `",                                   // 9
		"  return rows",                         // 10
		"}",                                     // 11
		"export class Repo {",                   // 12
		"  async one() {",                       // 13
		"    let e: import('node:fs').Dirent[]", // 14
		"    return reserved!<{ pid: number }[]>`select 1`", // 15
		"  }", // 16
		"}",   // 17
		"export const run = async () => sql<Row[]>`", // 18
		"  select 1", // 19
		"`;",         // 20
		"export function loop(unique: string[]) {",       // 21
		"  for (let i = 0; i < unique.length; i += 1) {", // 22
		"  }", // 23
		"}",   // 24
		"",
	}, "\n")
	checkSpans(t, spans(extractAll(t, map[string]string{"src/a.ts": src}, false), "src/a.ts"), map[string][2]int{
		"src.load":     {1, 3},
		"src.page":     {4, 11},
		"src.Repo":     {12, 17},
		"src.Repo.one": {13, 16},
		"src.run":      {18, 20},
		"src.loop":     {21, 24},
	})
}

// Any error outside the listed gaps leaves the end empty, also beside a listed one.
func TestExtract_DeclarationEndLinesAmbiguous(t *testing.T) {
	cases := map[string]string{
		"division and comment":      "export function a() {\n  return x! / 2 /* unfinished\n}\n",
		"division after braces":     "export function a() {\n  return {} / 2 /* unfinished\n}\n",
		"gap and unknown error":     "export function a() {\n  const = ;\n  return sql<Row[]>`select 1`\n}\n",
		"gap text in a comment":     "export function a() {\n  /* import(' */ x = = 1 /* ') */\n  return x! / 2 /* unfinished\n}\n",
		"gap and open comment":      "export function a() {\n  sql<Row[]>`x`\n  return x! / 2 /* unfinished\n}\n",
		"unclosed brace":            "export function a() {\n  if (x) {\n}\nfunction b() {}\n",
		"unclosed brace, extra end": "export function a() {\n  if (x) {\n}\nfunction b() {\n  c(\n}\n}\n",
		"unclosed template":         "export function a() {\n  const s = `x\n}\nfunction b() {\n  return `y`\n}\n",
		"unclosed template method":  "export class K {\n  a() {\n    const s = `x\n  }\n  b() {\n    return `y`\n  }\n}\n",
		"unclosed comment":          "export function a() {\n  x(\n  /*\n}\nexport function b() {}\n",
		"swallowed declaration":     "export function a() {\n  f(`${\n}\nexport function b() {\n  return 1\n}\n",
		"swallowed by open paren":   "export function a() {\n  if (x) { y(\n}\nexport function b() {\n}\n}\n",
		"stray brace after":         "export function a() {\n  return sql<Row[]>`select 1`\n} }\n",
	}
	for name, src := range unterminatedBodies {
		cases[name] = src
	}
	for name, src := range cases {
		for _, f := range extractAll(t, map[string]string{"src/a.ts": src}, false) {
			if f.Kind == facts.KindSymbol && (f.Name == "src.a" || f.Name == "src.K.a") && f.EndLine != 0 {
				t.Errorf("%s: %s end_line = %d, want none", name, f.Name, f.EndLine)
			}
		}
	}
}

// One statement with many declarators must not rescan itself per name.
func TestExtract_ManyDeclaratorsBounded(t *testing.T) {
	const n = 4000
	var b strings.Builder
	b.WriteString("export const a0 = 0")
	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, ",\n  a%d = %d", i, i)
	}
	b.WriteString("\nexport const {")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "\n  p%d,", i)
	}
	b.WriteString("\n} = o\n")
	start := time.Now()
	got := spans(extractAll(t, map[string]string{"src/a.ts": b.String()}, false), "src/a.ts")
	t.Logf("%d symbols in %v", len(got), time.Since(start))
	checkSpans(t, got, map[string][2]int{
		"src.a0":    {1, 1},
		"src.a3999": {1, n},
		"src.p0":    {n + 1, 2*n + 2},
		"src.p3999": {n + 1, 2*n + 2},
	})
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("extraction took %v", d)
	}
}

// Recovery reads each errored declaration once, not the file per declaration.
func TestExtract_ManyRecoveredDeclarationsBounded(t *testing.T) {
	const n = 2000
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "export function f%d() {\n  return sql<Row[]>`select 1`\n}\n", i)
	}
	start := time.Now()
	got := spans(extractAll(t, map[string]string{"src/a.ts": b.String()}, false), "src/a.ts")
	t.Logf("%d symbols in %v", len(got), time.Since(start))
	checkSpans(t, got, map[string][2]int{"src.f0": {1, 3}, "src.f1999": {3*n - 2, 3 * n}})
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("extraction took %v", d)
	}
}

// Bodies whose closing brace sits behind an unterminated token, or next to one
// the JSX blanking would disturb. None may get an end.
var unterminatedBodies = map[string]string{
	"block comment after <": "export function a() {\n  return x</* unfinished\n}\n",
	"line comment after <":  "export function a() {\n  return x<// unfinished\n}\n",
	"comment before >":      "export function a() {\n  return sql<R[]>`x` /* c */>\n}\n",
	"line comment before >": "export function a() {\n  x = = //> {\n}\n",
	"unterminated comment":  "export function a() {\n  return x /* unfinished\n}\n",
	"unterminated string":   "export function a() {\n  return x + 'unfinished\n}\n",
	"string after <":        "export function a() {\n  return x<'unfinished\n}\n",
	"unterminated template": "export function a() {\n  return x + `unfinished\n}\n",
	"template after <":      "export function a() {\n  return x</`unfinished\n}\n",
	"unterminated regexp":   "export function a() {\n  return x = /unfinished\n}\n",
}

// A recovered end closes a complete declaration: from its start to some point on
// that line the text alone, gaps repaired, parses without error. An end inside an
// open comment or string cannot pass.
func FuzzRecoveredEndLine(f *testing.F) {
	for _, src := range unterminatedBodies {
		f.Add(src)
	}
	f.Add("export function a() {\n  return sql<Row[]>`select 1`\n}\n")
	f.Add("export const a = () => {\n  return sql<Row[]>`select 1`;\n}\n;\n")
	f.Add("0<0[]>``\n#")
	f.Add("function A(){0<0[]>``}!\n0")
	parse := func(t *testing.T, src []byte) *sitter.Tree {
		parser := sitter.NewParser()
		defer parser.Close()
		if err := parser.SetLanguage(sitter.NewLanguage(typescript.LanguageTypescript())); err != nil {
			t.Fatal(err)
		}
		return parseSourceForFile(parser, src, "a.ts")
	}
	complete := func(t *testing.T, text []byte) bool {
		tree := parse(t, text)
		defer tree.Close()
		repaired := parse(t, knownGapsRepaired(tree.RootNode(), text))
		defer repaired.Close()
		return !repaired.RootNode().HasError()
	}
	f.Fuzz(func(t *testing.T, src string) {
		tree := parse(t, []byte(src))
		defer tree.Close()
		root := tree.RootNode()
		ends := &endLines{root: root, src: []byte(src), file: "a.ts"}
		defer ends.close()
		lines := strings.SplitAfter(src, "\n")
		for i := range root.NamedChildCount() {
			node := root.NamedChild(i)
			if inner := node.ChildByFieldName("declaration"); inner != nil {
				node = inner
			}
			// Only declarations are ever given an end.
			if !node.HasError() || !strings.HasSuffix(node.Kind(), "_declaration") {
				continue
			}
			end := ends.of(node)
			if end == 0 {
				continue
			}
			if end > len(lines) {
				t.Fatalf("end_line %d past the source %q", end, src)
			}
			from := len(strings.Join(lines[:end-1], ""))
			to := from + len(lines[end-1])
			from = max(from, int(node.StartByte())+1)
			found := false
			for ; to >= from && !found; to-- {
				found = complete(t, []byte(src[node.StartByte():to]))
			}
			if !found {
				t.Fatalf("end_line %d of %q closes no complete declaration", end, src)
			}
		}
	})
}
