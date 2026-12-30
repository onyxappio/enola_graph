package tsextractor

import (
	"testing"

	"github.com/enola-labs/enola/internal/facts"
)

// A name the barrel exports itself wins over every `export *`, whether the star
// would supply a value or a namespace.
func TestUsesLinks_ExplicitExportWinsOverStar(t *testing.T) {
	files := map[string]string{
		"lib/lib.ts":  "export function fn() { return 1 }\n",
		"star/a.ts":   "export * as api from '../lib/lib'\nexport * as other from '../lib/lib'\nexport * as main from '../lib/lib'\n",
		"named/b.ts":  "export const api = { fn: () => 42 }\nconst x = { fn: () => 1 }\nexport { x as other }\nexport default { fn: () => 2 }\n",
		"bar/both.ts": "export * from '../star/a'\nexport { api, other, default as main } from '../named/b'\n",
		"bar/ext.ts":  "export * from '../star/a'\nexport { api } from 'some-package'\n",
		"bar/two.ts":  "export * from '../named/b'\nexport * as api from '../lib/lib'\n",
		"bar/dflt.ts": "export * from '../named/b'\n",
		"app/use.ts": `import { api, other, main } from '../bar/both'
import { api as aliased } from '../bar/both'
import { api as foreign } from '../bar/ext'
import { api as space } from '../bar/two'
import dflt from '../bar/dflt'
export const useIt = api.fn()
export const useAlias = aliased.fn()
export const useOther = other.fn()
export const useMain = main.fn()
export const useForeign = foreign.fn()
export const useSpace = space.fn()
export const useDefault = dflt.fn()
`,
	}
	ff := extractUses(t, files, "app/use.ts")
	for source, target := range map[string]string{
		"app.useIt": "named.api", "app.useAlias": "named.api", "app.useOther": "named.other",
	} {
		wantLinks(t, ff, source, "uses_value "+target)
		wantNoLink(t, ff, source, "lib.fn")
	}
	wantNoLink(t, ff, "app.useMain", "lib.fn")
	wantNoLink(t, ff, "app.useForeign", "lib.fn")
	wantLinks(t, ff, "app.useSpace", "calls lib.fn")
	// `export *` never passes a default on.
	wantNoLink(t, ff, "app.useDefault", "named.default")
}

// An import and a local declaration of the same name live in different spaces.
func TestUsesLinks_LocalBindingsPerSpace(t *testing.T) {
	files := map[string]string{
		"lib/a.ts": "export const X = 1\nexport interface T { a: 1 }\nexport default class D {}\nexport const Y = 2\n",
		"app/use.tsx": `import D, { X, T, Y as Z } from '../lib/a'
type X = string
const T = 8
type Z = number
export type A = X
export const B = T
export type C = Z
export const E = Z
export type F = typeof X
export const G: T = { a: 1 }
export function nested() { type D = 1; const v: D = 1; return new D() }
export function generic<X,>(x: X) { return x }
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	wantLinks(t, ff, "app.A", "uses_type app.X")
	wantNoLink(t, ff, "app.A", "lib.X")
	wantLinks(t, ff, "app.B", "uses_value app.T")
	wantNoLink(t, ff, "app.B", "lib.T")
	wantLinks(t, ff, "app.C", "uses_type app.Z")
	wantNoLink(t, ff, "app.C", "lib.Y")
	// The other space still reaches the import.
	wantLinks(t, ff, "app.E", "uses_value lib.Y")
	wantLinks(t, ff, "app.F", "uses_type lib.X")
	wantLinks(t, ff, "app.G", "uses_type lib.T")
	wantLinks(t, ff, "app.nested", "calls lib.D")
	wantNoLink(t, ff, "app.generic", "lib.X")
}

// The own name of a function or class expression is bound inside it only.
func TestUsesLinks_ExpressionOwnName(t *testing.T) {
	files := map[string]string{
		"lib/a.ts": "export function fn() {}\nexport function Panel() {}\nexport default function main() {}\n",
		"app/use.tsx": `import main, { fn, Panel as View } from '../lib/a'
export const named = function fn() { return fn }
export const expr = class View { self(): View { return View } }
export const byDefault = function main() { return main }
export const gen = function* fn() { yield fn }
export const after = () => [fn, View, main]
export function outer() { const x = function fn() { return fn }; return fn }
export const generic = class View<T,> { make(): T[] { return [View as any] } }
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	for _, source := range []string{"app.named", "app.expr", "app.byDefault", "app.gen", "app.generic"} {
		if got := useLinks(ff, source); len(got) != 0 {
			t.Errorf("%s: own name linked outward: %v", source, got)
		}
	}
	wantNoLink(t, ff, "app.expr.self", "lib.Panel")
	wantLinks(t, ff, "app.after", "uses_value lib.fn", "uses_value lib.Panel", "uses_value lib.main")
	wantLinks(t, ff, "app.outer", "uses_value lib.fn")
}

// A qualified tag looks its root up where it is written; `<div/>` names nothing.
func TestUsesLinks_JSXTagRoots(t *testing.T) {
	files := map[string]string{
		"lib/a.tsx": "export function Widget() { return null }\nexport const Menu = { Item: () => null }\nexport default function main() {}\n",
		"app/use.tsx": `import * as NS from '../lib/a'
import main, { Menu as M, Widget as span } from '../lib/a'
const div = 8
export function B2(NS: any) { return <NS.Widget /> }
export function B3() { return <div /> }
export function B4() { const M = local(); return <M.Item /> }
export function B5<T,>(x: T) { { const NS = x; return <NS.Widget></NS.Widget> } }
export function B6() { return <main><span /></main> }
export function B7() { return <my-element /> }
export function Ok() { return <NS.Widget /> }
export function Ok2() { return <M.Item></M.Item> }
const Ctx = { Provider: () => null }
export function Shadowed(Ctx: any) { return <Ctx.Provider /> }
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	for _, source := range []string{"app.B2", "app.B3", "app.B4", "app.B5", "app.B6", "app.B7"} {
		for _, target := range []string{"lib.Widget", "lib.Menu", "app.div", "lib.main"} {
			wantNoLink(t, ff, source, target)
		}
	}
	wantLinks(t, ff, "app.Ok", "calls lib.Widget")
	wantLinks(t, ff, "app.Ok2", "calls lib.Menu")
	wantNoLink(t, ff, "app.Shadowed", "app.Ctx")
}

// Transparent wrappers around a callee leave it a call.
func TestUsesLinks_WrappedCallee(t *testing.T) {
	files := map[string]string{
		"lib/a.ts": "export function fn() {}\nexport class K {}\nexport default function main() {}\n",
		"app/use.tsx": `import main, { fn as f, K } from '../lib/a'
import * as NS from '../lib/a'
export const a = (f)()
export const b = f!()
export const c = (f as () => number)()
export const d = (f satisfies unknown)()
export const e = ((main!) as any)()
export const g = new (K as any)()
export const h = (NS.fn)!()
export function nested() { return () => ((f))<string>() }
export async function awaited() { return await f<string>() }
export async function awaitedMember() { return await NS.fn<string>() }
export async function awaitedOnly() { return (await f)<string> }
export const passed = use((f))
export const typed = x as typeof f
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	for source, target := range map[string]string{
		"app.a": "lib.fn", "app.b": "lib.fn", "app.c": "lib.fn", "app.d": "lib.fn",
		"app.e": "lib.main", "app.g": "lib.K", "app.h": "lib.fn", "app.nested": "lib.fn",
		"app.awaited": "lib.fn", "app.awaitedMember": "lib.fn",
	} {
		wantLinks(t, ff, source, "calls "+target)
	}
	wantLinks(t, ff, "app.passed", "uses_value lib.fn")
	wantLinks(t, ff, "app.typed", "uses_type lib.fn")
}

// A re-export written as a type is a type use, per statement and per specifier.
func TestUsesLinks_TypeOnlyReexports(t *testing.T) {
	lib := "export type T = 1\nexport interface U {}\nexport class K {}\nexport default class D {}\n"
	for name, tc := range map[string]struct{ consumer, want string }{
		"statement":         {"export type { T } from '../lib/a'\n", "uses_type lib.T"},
		"specifier":         {"export { type T } from '../lib/a'\n", "uses_type lib.T"},
		"alias":             {"export type { U as V } from '../lib/a'\n", "uses_type lib.U"},
		"default":           {"export type { default as X } from '../lib/a'\n", "uses_type lib.D"},
		"local":             {"import { T } from '../lib/a'\nexport type { T }\n", "uses_type lib.T"},
		"local specifier":   {"import { U as V } from '../lib/a'\nexport { type V }\n", "uses_type lib.U"},
		"local type import": {"import type { K } from '../lib/a'\nexport { K }\n", "uses_type lib.K"},
		"value":             {"export { K } from '../lib/a'\n", "uses_value lib.K"},
		"local value":       {"import { K } from '../lib/a'\nexport { K }\n", "uses_value lib.K"},
	} {
		ff := extractUses(t, map[string]string{"lib/a.ts": lib, "app/index.ts": tc.consumer}, "app/index.ts")
		got := useLinks(ff, "app/index.ts")
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: got %v, want %q", name, got, tc.want)
		}
	}
}

func TestUsesLinks_ExportedClassDecorators(t *testing.T) {
	files := map[string]string{
		"lib/a.ts": "export function dec(x?: any): any {}\nexport default function main(): any {}\n",
		"app/use.tsx": `import main, { dec as d } from '../lib/a'
@d
export class Decorated {}
@main() @d({ a: 1 })
export abstract class Both<T,> {}
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	wantLinks(t, ff, "app.Decorated", "uses_value lib.dec")
	wantLinks(t, ff, "app.Both", "calls lib.dec", "calls lib.main")
	if got := useLinks(ff, "app/use.tsx"); len(got) != 0 {
		t.Errorf("file keeps decorator links: %v", got)
	}
	ff = extractUses(t, map[string]string{
		"lib/a.ts":   files["lib/a.ts"],
		"app/dft.ts": "import { dec } from '../lib/a'\n@dec\nexport default class Main {}\n",
	}, "app/dft.ts")
	wantLinks(t, ff, "app.Main", "uses_value lib.dec")
}

func TestUsesLinks_OverloadSignatures(t *testing.T) {
	files := map[string]string{
		"lib/a.ts": "export type T = 1\nexport type U = 2\nexport default class D {}\n",
		"app/use.tsx": `import D, { T, U as V } from '../lib/a'
export function calc(x: T): T
// the second form
export function calc<G,>(x: V, g: G): D
export function calc(x: any) { return x }
export class C {
  run(x: T): void
  run(x: any) {}
  static run(x: V): void
  static run(x: any) {}
}
export function outer() {
  function inner(x: T): void
  function inner(x: any) {}
}
`,
	}
	ff := extractUses(t, files, "app/use.tsx")
	wantLinks(t, ff, "app.calc", "uses_type lib.T", "uses_type lib.U", "uses_type lib.D")
	wantLinks(t, ff, "app.C.run", "uses_type lib.T")
	wantLinks(t, ff, "app.outer", "uses_type lib.T")
	if got := useLinks(ff, "app/use.tsx"); len(got) != 0 {
		t.Errorf("file keeps signature links: %v", got)
	}
	// No implementation right after the signature: the file keeps the link.
	ff = extractUses(t, map[string]string{
		"lib/a.ts": files["lib/a.ts"],
		"app/x.ts": "import { T } from '../lib/a'\nexport declare function only(x: T): void\nexport function gap(x: T): void\nexport const between = 1\nexport function gap(x: any) {}\n",
	}, "app/x.ts")
	wantNoLink(t, ff, "app.gap", "lib.T")
	wantLinks(t, ff, "app/x.ts", "uses_type lib.T")
}

// `import * as api; export {api}` passes a module on, past any star.
func TestUsesLinks_LocalExportOfNamespaceImport(t *testing.T) {
	files := map[string]string{
		"lib/lib.ts":   "export function fn() {}\n",
		"two/two.ts":   "export function fn() {}\n",
		"bar/a.ts":     "export * as api from '../lib/lib'\n",
		"bar/same.ts":  "export * from './a'\nimport * as api from '../lib/lib'\nexport { api }\n",
		"bar/other.ts": "export * from './a'\nimport * as space from '../two/two'\nexport { space as api }\n",
		"bar/chain.ts": "export { api as again } from './other'\n",
		"app/use.ts": `import { api } from '../bar/same'
import { api as second } from '../bar/other'
import { again } from '../bar/chain'
export const probe = api.fn()
export const probeOther = second.fn()
export const probeChain = again.fn()
`,
	}
	ff := extractUses(t, files, "app/use.ts")
	wantLinks(t, ff, "app.probe", "calls lib.fn")
	wantLinks(t, ff, "app.probeOther", "calls two.fn")
	wantNoLink(t, ff, "app.probeOther", "lib.fn")
	wantLinks(t, ff, "app.probeChain", "calls two.fn")
}

func TestUsesLinks_MethodSignatureParameters(t *testing.T) {
	ff := extractUses(t, map[string]string{
		"lib/a.ts": "export function fn() {}\nexport type T = 1\nexport function other() {}\n",
		"app/use.ts": `import { fn, T, other } from '../lib/a'
export class C {
  method(fn: T): typeof fn
  method(x: any) { return x }
}
export interface I { run(other: T): typeof other }
export abstract class A { abstract go(fn: T): typeof fn }
`,
	}, "app/use.ts")
	wantLinks(t, ff, "app.C.method", "uses_type lib.T")
	wantNoLink(t, ff, "app.C.method", "lib.fn")
	wantNoLink(t, ff, "app.I", "lib.other")
	wantNoLink(t, ff, "app.A", "lib.fn")
}

// A comment before the callee does not change what is called.
func TestUsesLinks_CommentedCallee(t *testing.T) {
	ff := extractUses(t, map[string]string{
		"lib/a.ts": "export function fn() {}\nexport class Panel {}\n",
		"app/use.ts": `import { fn, Panel } from '../lib/a'
export const d = (/* hi */ fn)()
export const p = (/*#__PURE__*/ fn!)()
export const n = new (/* note */ Panel)()
export const c = ((/* a */ /* b */ fn) as any)()
export async function w() { return await /* why */ fn<string>() }
`,
	}, "app/use.ts")
	for _, source := range []string{"app.d", "app.p", "app.c", "app.w"} {
		wantLinks(t, ff, source, "calls lib.fn")
	}
	wantLinks(t, ff, "app.n", "calls lib.Panel")
}

// The value and the type of one exported name can be declared apart.
func TestUsesLinks_ExportedValueAndTypeApart(t *testing.T) {
	files := map[string]string{
		"lib/lib.ts":   "export interface T { a: 1 }\nexport const V = 1\n",
		"out/out.ts":   "import type { T } from '../lib/lib'\nconst T = 8\nexport { T }\n",
		"out/plain.ts": "import { T as Renamed } from '../lib/lib'\nconst Renamed = 8\nexport { Renamed as T }\n",
		"out/rev.ts":   "import { V } from '../lib/lib'\ntype V = string\nexport { V }\n",
		"out/only.ts":  "import type { T } from '../lib/lib'\nconst T = 8\nexport type { T }\n",
		"bar/star.ts":  "export * from '../out/out'\n",
		"bar/named.ts": "export { T as U } from '../out/out'\n",
		"app/use.ts": `import { T } from '../out/out'
import { T as P } from '../out/plain'
import { V } from '../out/rev'
import { T as O } from '../out/only'
import { T as S } from '../bar/star'
import { U } from '../bar/named'
import * as ns from '../out/out'
export type G = ns.T
export type A = T
export const a = T
export type B = P
export type C = V
export const c = V
export type D = O
export type E = S
export type F = U
`,
		"app/re.ts":  "export { T } from '../out/out'\n",
		"app/reT.ts": "export type { T } from '../out/out'\n",
	}
	out := extractUses(t, files, "out/out.ts")
	wantLinks(t, out, "out/out.ts", "uses_type lib.T", "uses_value out.T")
	rev := extractUses(t, files, "out/rev.ts")
	wantLinks(t, rev, "out/rev.ts", "uses_value lib.V", "uses_type out.V")
	only := extractUses(t, files, "out/only.ts")
	wantLinks(t, only, "out/only.ts", "uses_type lib.T")
	wantNoLink(t, only, "out/only.ts", "out.T")
	ff := extractUses(t, files, "app/use.ts")
	for _, source := range []string{"app.A", "app.B", "app.D", "app.E", "app.F", "app.G"} {
		wantLinks(t, ff, source, "uses_type lib.T")
		wantNoLink(t, ff, source, "out.T")
	}
	wantLinks(t, ff, "app.a", "uses_value out.T")
	wantNoLink(t, ff, "app.a", "lib.T")
	wantLinks(t, ff, "app.C", "uses_type out.V")
	wantLinks(t, ff, "app.c", "uses_value lib.V")
	wantLinks(t, extractUses(t, files, "app/re.ts"), "app/re.ts", "uses_value out.T", "uses_type lib.T")
	got := useLinks(extractUses(t, files, "app/reT.ts"), "app/reT.ts")
	if len(got) != 1 || got[0] != "uses_type lib.T" {
		t.Errorf("type re-export: %v", got)
	}
}

// `typeof` asks for the value of a split export, through a namespace or an
// import type, as bare `typeof T` does. A type name asks for the type.
func TestUsesLinks_TypeQueryOfSplitExport(t *testing.T) {
	files := map[string]string{
		"lib/lib.ts": "export interface T { a: 1 }\n",
		"out/out.ts": "import type { T } from '../lib/lib'\nconst T = 8\nexport { T }\n",
		"app/use.ts": `import * as NS from '../out/out'
export type A = NS.T
export type B = typeof NS.T
export let c: typeof NS.T
export type D = keyof typeof NS.T
export type E = typeof NS.T[]
export type F = typeof import('../out/out').T
export type G = import('../out/out').T
`,
	}
	ff := extractUses(t, files, "app/use.ts")
	for _, source := range []string{"app.A", "app.G"} {
		wantLinks(t, ff, source, "uses_type lib.T")
		wantNoLink(t, ff, source, "out.T")
	}
	for _, source := range []string{"app.B", "app.c", "app.D", "app.E", "app.F"} {
		wantLinks(t, ff, source, "uses_type out.T")
		wantNoLink(t, ff, source, "lib.T")
	}
}

// A computed method name is evaluated outside the method's parameters.
func TestUsesLinks_ComputedNameOutsideParameters(t *testing.T) {
	files := map[string]string{
		"lib/keys.ts": "export const key = 'method' as const\n",
		"app/use.ts":  "import { key } from '../lib/keys'\n",
	}
	for name, body := range map[string]string{
		"A": "export abstract class A { abstract [key](key: string): string }\n",
		"I": "export interface I { [key](key: string): string }\n",
		"C": "export class C { [key](key: string) { return key } }\n",
		"O": "export const O = { [key](key: string) { return key } }\n",
	} {
		files["app/use.ts"] = "import { key } from '../lib/keys'\n" + body
		ff := extractUses(t, files, "app/use.ts")
		// An interface body is a type position to the graph.
		want := facts.RelUsesValue
		if name == "I" {
			want = facts.RelUsesType
		}
		found := false
		for _, f := range ff {
			for _, r := range f.Relations {
				found = found || r.Kind == want && r.Target == "lib.key"
			}
		}
		if !found {
			t.Errorf("%s: the computed name lost its link", name)
		}
	}
}

// Function types and call signatures have no parameter scope: a parameter
// named like an import does not take its qualified types or the `typeof` in a
// generic default or constraint.
func TestUsesLinks_FunctionTypesKeepOuterNames(t *testing.T) {
	ff := extractUses(t, map[string]string{
		"lib/lib.ts": "export interface T { a: 1 }\nexport const fn = 42\n",
		"app/use.ts": `import type * as api from '../lib/lib'
import { fn } from '../lib/lib'
export type Handler = (api: api.T) => api.T
export type Nested = () => (api: api.T) => void
export type Ctor = new (api: api.T) => api.T
export interface Call { (api: api.T): api.T }
export interface Make { new (api: api.T): api.T }
export type Def = <U = typeof fn>(fn: string) => U
export type Ext = <U extends typeof fn>(fn: string) => U
export type NewDef = new <U = typeof fn>(fn: string) => U
export interface CallDef { <U = typeof fn>(fn: string): U }
export interface MakeDef { new <U extends typeof fn>(fn: string): U }
`,
	}, "app/use.ts")
	for _, source := range []string{"app.Handler", "app.Nested", "app.Ctor", "app.Call", "app.Make"} {
		wantLinks(t, ff, source, "uses_type lib.T")
	}
	for _, source := range []string{"app.Def", "app.Ext", "app.NewDef", "app.CallDef", "app.MakeDef"} {
		wantLinks(t, ff, source, "uses_type lib.fn")
	}
}

// A signature's type parameters are written outside its parameters.
func TestUsesLinks_SignatureTypeParameters(t *testing.T) {
	ff := extractUses(t, map[string]string{
		"lib/a.ts": "export const fn = 42\n",
		"app/use.ts": `import { fn } from '../lib/a'
export declare function sig<U = typeof fn>(fn: string): U
export function over<U extends typeof fn>(fn: string): U
export function over(x: any) { return x }
export class C {
  method<U = typeof fn>(fn: string): U
  method(x: any) { return x }
}
export abstract class A { abstract go<U extends typeof fn>(fn: string): U }
export interface I { run<U = typeof fn>(fn: string): U }
export declare function own(fn: string): typeof fn
`,
	}, "app/use.ts")
	// The ambient signature has no fact of its own: its link stays on the file.
	for _, source := range []string{"app/use.ts", "app.over", "app.C.method", "app.A", "app.I"} {
		wantLinks(t, ff, source, "uses_type lib.fn")
	}
	wantNoLink(t, ff, "app.own", "lib.fn")
}
