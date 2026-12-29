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

// Every input on which a review found a wrong end, or that guards one. A
// declaration with a syntax error, or one after it on its closing line, has none.
func TestExtract_DeclarationEndLinesNoneOnSyntaxError(t *testing.T) {
	cases := map[string]string{
		"comment in tag type args":     "export function a() {\n  return sql<import('x').T /*\n, X[]>`sql`;\n}\n",
		"generic tagged template":      "export function a() {\n  return sql<Row[]>`select 1`\n}\n",
		"generic tag, arrow statement": "export const a = () => {\n  return sql<Row[]>`select 1`;\n}\n;\n",
		"generic tag, zero":            "function a(){0<0[]>``}!\n0",
		"import type":                  "export function a(): import('x').T[] {\n  return []\n}\n",
		"block comment after <":        "export function a() {\n  return x</* unfinished\n}\n",
		"line comment after <":         "export function a() {\n  return x<// unfinished\n}\n",
		"comment before >":             "export function a() {\n  return sql<R[]>`x` /* c */>\n}\n",
		"line comment before >":        "export function a() {\n  x = = //> {\n}\n",
		"unterminated comment":         "export function a() {\n  return x /* unfinished\n}\n",
		"unterminated string":          "export function a() {\n  return x + 'unfinished\n}\n",
		"string after <":               "export function a() {\n  return x<'unfinished\n}\n",
		"unterminated template":        "export function a() {\n  return x + `unfinished\n}\n",
		"template after <":             "export function a() {\n  return x</`unfinished\n}\n",
		"unterminated regexp":          "export function a() {\n  return x = /unfinished\n}\n",
		"division and comment":         "export function a() {\n  return x! / 2 /* unfinished\n}\n",
		"division after braces":        "export function a() {\n  return {} / 2 /* unfinished\n}\n",
		"gap text in a comment":        "export function a() {\n  /* import(' */ x = = 1 /* ') */\n  return x! / 2 /* unfinished\n}\n",
		"unclosed brace":               "export function a() {\n  if (x) {\n}\nfunction b() {}\n",
		"unclosed brace, extra end":    "export function a() {\n  if (x) {\n}\nfunction b() {\n  c(\n}\n}\n",
		"unclosed template":            "export function a() {\n  const s = `x\n}\nfunction b() {\n  return `y`\n}\n",
		"swallowed declaration":        "export function a() {\n  f(`${\n}\nexport function b() {\n  return 1\n}\n",
		"swallowed by open paren":      "export function a() {\n  if (x) { y(\n}\nexport function b() {\n}\n}\n",
		"stray brace after":            "export function a() {\n} }\n",
		"error in the next statement":  "export function a() {\n} const = ;\n",
		"error two statements on":      "export function a() {\n} b(); const = ;\n",
	}
	for name, src := range cases {
		found := false
		for _, f := range extractAll(t, map[string]string{"src/a.ts": src}, false) {
			if f.Kind != facts.KindSymbol || f.Name != "src.a" {
				continue
			}
			found = true
			if f.EndLine != 0 {
				t.Errorf("%s: end_line = %d, want none", name, f.EndLine)
			}
		}
		if !found {
			t.Logf("%s: no symbol for a", name)
		}
	}
}

// Valid TypeScript a review got line 1 for. The grammar's verdict decides: no end
// if it reports an error, line 3 if it parses cleanly. Never line 1.
func TestExtract_DeclarationEndLinesImportTypeAcrossLines(t *testing.T) {
	src := "export type a = [import('x').A[]] | typeof import(\n 'x'\n)\n"
	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(typescript.LanguageTypescript())); err != nil {
		t.Fatal(err)
	}
	tree := parseSourceForFile(parser, []byte(src), "a.ts")
	defer tree.Close()
	want := 3
	if tree.RootNode().HasError() {
		want = 0
	}
	f, ok := findFact(extractAll(t, map[string]string{"src/a.ts": src}, false), "src.a")
	if !ok || f.EndLine != want {
		t.Fatalf("found=%v end_line = %d, want %d (parse error: %v)", ok, f.EndLine, want, want == 0)
	}
	t.Logf("end_line = %d, parse error: %v", f.EndLine, want == 0)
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

// TypeScript counts a later semicolon as part of a class field and of an export
// assignment, but not of a method or a function or class declaration.
func TestExtract_DeclarationEndLinesDetachedSemicolon(t *testing.T) {
	for _, sep := range []struct {
		text  string
		lines int // lines from the declaration's last token to the semicolon
	}{{"\n;", 1}, {"\n\n  ;", 2}, {"\n// c\n;", 2}, {"\n/* c\n */\n;", 3}, {" // c\n;", 1}, {" /* c */\n;", 1}} {
		for _, file := range []string{"src/a.ts", "src/a.tsx"} {
			class := "export class K {\n  f = () => {\n    return 1;\n  }" + sep.text + "\n  d = 1" + sep.text +
				"\n  m() {\n  }" + sep.text + "\n}\n"
			f := 4 + sep.lines     // f ends
			d := f + 1 + sep.lines // d ends
			m := d + 2             // m ends, its semicolon not counted
			got := spans(extractAll(t, map[string]string{file: class}, false), file)
			checkSpans(t, got, map[string][2]int{
				"src.K.f": {2, f},
				"src.K.d": {f + 1, d},
				"src.K.m": {d + 1, m},
			})
			value := "export default {\n  a: 1,\n}" + sep.text + "\n"
			checkSpans(t, spans(extractAll(t, map[string]string{file: value}, false), file),
				map[string][2]int{"src.A": {1, 3 + sep.lines}})
			wrapped := "export default ({\n  a: 1,\n}\n) as\nany" + sep.text + "\n"
			checkSpans(t, spans(extractAll(t, map[string]string{file: wrapped}, false), file),
				map[string][2]int{"src.A": {1, 5 + sep.lines}})
			fn := "export default function () {\n}" + sep.text + "\n"
			checkSpans(t, spans(extractAll(t, map[string]string{file: fn}, false), file),
				map[string][2]int{"src.A": {1, 2}})
		}
	}
}

// The end of an export assignment belongs to the exported value's symbol only:
// members of a wrapped class keep their own, as TypeScript reports them.
func TestExtract_DeclarationEndLinesWrappedDefaultMembers(t *testing.T) {
	const body = " {\n  f() { return 1 }\n  x = 1;\n  constructor(\n    private p: number,\n  ) {\n  }\n}"
	for _, w := range []struct {
		open, close string
		before      int  // lines before the class
		after       int  // lines after the class in the statement
		members     bool // whether the class members are extracted
	}{
		{"(", ")", 0, 0, true},
		{"(\n", "\n)\n;", 1, 2, true},
		{"(", ") as any", 0, 0, true},
		{"", " as\nany", 0, 1, true},
		{"", " satisfies\nany", 0, 1, true},
		{"(", ")!\n;", 0, 1, true},
		{"memo(\n", "\n)", 1, 1, false},
		{"{ k: ", "\n}", 0, 1, false},
		{"[", "\n]", 0, 1, false},
	} {
		for _, name := range []string{"K", ""} {
			for _, file := range []string{"src/a.ts", "src/a.tsx"} {
				head := "class"
				symbol := "src.A"
				if name != "" {
					head += " " + name
					if w.members {
						symbol = "src." + name
					}
				}
				src := "export default " + w.open + head + body + w.close + "\n"
				c := 1 + w.before // the line of `class`
				want := map[string][2]int{symbol: {1, c + 7 + w.after}}
				if w.members {
					want[symbol] = [2]int{c, c + 7 + w.after}
					want[symbol+".f"] = [2]int{c + 1, c + 1}
					want[symbol+".x"] = [2]int{c + 2, c + 2}
					want[symbol+".constructor"] = [2]int{c + 3, c + 6}
					want[symbol+".p"] = [2]int{c + 4, c + 4}
				}
				got := spans(extractAll(t, map[string]string{file: src}, false), file)
				if len(got) != len(want) {
					t.Errorf("%q: spans = %v, want %v", src, got, want)
					continue
				}
				checkSpans(t, got, want)
			}
		}
	}
}
