package tsextractor

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/enola-labs/enola/internal/facts"
)

// Element-level reference links: the declaration that names a target is the
// source of the link; the file stays the source only for module-level code.

func extractUses(t *testing.T, files map[string]string, rel string) []facts.Fact {
	t.Helper()
	root := t.TempDir()
	known := map[string]bool{}
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		known[name] = true
	}
	read := func(p string) []byte {
		b, err := os.ReadFile(root + "/" + p)
		if err != nil {
			return nil
		}
		return b
	}
	ff, _, _, _, _, _ := New().extractFile([]byte(files[rel]), rel, false, false, false, false, false, false, false,
		graphqlServerContext{}, ormFlags{}, nil, known, read, nil, nil, newNamedExportCache(), nil, map[string]bool{}, map[string]bool{})
	return ff
}

// useLinks lists "kind target" for one fact, without declares and implements.
func useLinks(ff []facts.Fact, name string) []string {
	var out []string
	for _, f := range ff {
		if f.Name != name {
			continue
		}
		for _, r := range f.Relations {
			switch r.Kind {
			case facts.RelCalls, facts.RelUsesType, facts.RelUsesValue, facts.RelInstantiates:
				out = append(out, r.Kind+" "+r.Target)
			}
		}
	}
	sort.Strings(out)
	return out
}

func wantLinks(t *testing.T, ff []facts.Fact, source string, links ...string) {
	t.Helper()
	got := useLinks(ff, source)
	have := map[string]bool{}
	for _, l := range got {
		have[l] = true
	}
	for _, l := range links {
		if !have[l] {
			t.Errorf("%s: missing %q; has %v", source, l, got)
		}
	}
}

func wantNoLink(t *testing.T, ff []facts.Fact, source, target string) {
	t.Helper()
	for _, l := range useLinks(ff, source) {
		if strings.HasSuffix(l, " "+target) {
			t.Errorf("%s: unwanted %q", source, l)
		}
	}
}

const usesLib = `export interface User { id: string }
export type Id = string
export class Base {}
export class Repo { find() {} static make() {} }
export const LIMIT = 10
export const table = {}
export function helper() {}
export function Card() {}
export default function main() {}
`

func usesFiles(consumer string) map[string]string {
	return map[string]string{
		"lib/a.ts":         usesLib,
		"lib/barrel.ts":    "export * as ns from './a'\n",
		"app/use.tsx":      consumer,
		"package.json":     `{"name":"x"}`,
		"lib/unrelated.ts": "export const other = 1\n",
	}
}

func TestUsesLinks_TypePositions(t *testing.T) {
	ff := extractUses(t, usesFiles(`import { User, Id, Base, Repo, LIMIT } from '../lib/a'
export function annotated(u: User): Id { return u.id }
export function generic(m: Map<Id, User[]>) {}
export interface Admin extends User { n: number }
export type Box = { u: User }
export class Impl implements User { id = '' }
export class Sub extends Base {}
export const sat = {} satisfies User
export type T = typeof LIMIT
export function cast(x: unknown) { return x as User }
export class Holder { repo?: Repo; take(id: Id) {} }
`), "app/use.tsx")
	wantLinks(t, ff, "app.annotated", "uses_type lib.User", "uses_type lib.Id")
	wantLinks(t, ff, "app.generic", "uses_type lib.User", "uses_type lib.Id")
	wantLinks(t, ff, "app.Admin", "uses_type lib.User")
	wantLinks(t, ff, "app.Box", "uses_type lib.User")
	wantLinks(t, ff, "app.Sub", "uses_value lib.Base")
	wantLinks(t, ff, "app.sat", "uses_type lib.User")
	wantLinks(t, ff, "app.T", "uses_type lib.LIMIT")
	wantLinks(t, ff, "app.cast", "uses_type lib.User")
	wantLinks(t, ff, "app.Holder.repo", "uses_type lib.Repo")
	wantLinks(t, ff, "app.Holder.take", "uses_type lib.Id")
	if got := useLinks(ff, "app/use.tsx"); len(got) != 0 {
		t.Errorf("file keeps links although every use is inside a declaration: %v", got)
	}
}

func TestUsesLinks_ValuesCallsAndJSX(t *testing.T) {
	ff := extractUses(t, usesFiles(`import main, { LIMIT, table, helper, Card, Repo } from '../lib/a'
export const derived = LIMIT + 1
export const shorthand = () => ({ table })
export function passes() { register(helper) }
export function renders() { return <Card size={LIMIT} /> }
export function creates() { return new Repo() }
export function statics() { return Repo.make }
export function deflt() { main() }
export const config = { handler: helper, list: [table] }
`), "app/use.tsx")
	wantLinks(t, ff, "app.derived", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app.shorthand", "uses_value lib.table")
	wantLinks(t, ff, "app.passes", "uses_value lib.helper")
	wantLinks(t, ff, "app.renders", "calls lib.Card", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app.statics", "uses_value lib.Repo")
	wantLinks(t, ff, "app.deflt", "calls lib.main")
	wantLinks(t, ff, "app.config", "uses_value lib.helper", "uses_value lib.table")
	if got := useLinks(ff, "app/use.tsx"); len(got) != 0 {
		t.Errorf("file keeps links: %v", got)
	}
}

func TestUsesLinks_ModuleForms(t *testing.T) {
	ff := extractUses(t, usesFiles(`import * as all from '../lib/a'
import { ns } from '../lib/barrel'
export function space(u: all.User) { return all.LIMIT + all.helper() }
export function reexported() { return ns.table }
export function typeImport(u: import('../lib/a').User) {}
export async function destructured() { const { helper, LIMIT: max } = await import('../lib/a'); helper(); return max }
export async function named() { const m = await import('../lib/a'); return m.table }
export function thenPattern() { return import('../lib/a').then(({ helper, table: t }) => helper(t)) }
export function thenName() { return import('../lib/a').then(m => m.LIMIT) }
export async function inline() { return (await import('../lib/a')).table }
export function required() { const { helper } = require('../lib/a'); helper() }
export function unpacked() { const { table: t, LIMIT, ...rest } = all; return [t, LIMIT, rest] }
const { table: one, LIMIT: two } = all
export function requiredMember() { return require('../lib/a').LIMIT }
`), "app/use.tsx")
	wantLinks(t, ff, "app.space", "uses_type lib.User", "uses_value lib.LIMIT", "calls lib.helper")
	wantLinks(t, ff, "app.reexported", "uses_value lib.table")
	wantLinks(t, ff, "app.typeImport", "uses_type lib.User")
	wantLinks(t, ff, "app.destructured", "calls lib.helper", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app.named", "uses_value lib.table")
	wantLinks(t, ff, "app.thenPattern", "calls lib.helper", "uses_value lib.table")
	wantLinks(t, ff, "app.thenName", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app.inline", "uses_value lib.table")
	wantLinks(t, ff, "app.required", "calls lib.helper")
	wantLinks(t, ff, "app.requiredMember", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app.unpacked", "uses_value lib.table", "uses_value lib.LIMIT")
	// At module level each name reads only its own export.
	wantLinks(t, ff, "app.one", "uses_value lib.table")
	wantNoLink(t, ff, "app.one", "lib.LIMIT")
	wantLinks(t, ff, "app.two", "uses_value lib.LIMIT")
	wantNoLink(t, ff, "app.two", "lib.table")
}

func TestUsesLinks_SameFileAndMembers(t *testing.T) {
	ff := extractUses(t, usesFiles(`interface Props { a: number }
const SIZE = 2
function draw() {}
export function view(p: Props) { return SIZE }
export const table = [draw]
export class Painter {
  static scale = 1
  width = SIZE
  run() { return this.width + Painter.scale }
}
export function reads() { return Painter.scale }
export function shadow(SIZE: number) { const draw = 1; return SIZE + draw }
export function hoisted(x: boolean) { if (x) { var SIZE = 1 } return SIZE }
export function types<Props>(p: Props) {}
export function keys(m: { [SIZE: string]: number }, f: (draw: number) => void) {}
`), "app/use.tsx")
	wantLinks(t, ff, "app.view", "uses_type app.Props", "uses_value app.SIZE")
	wantLinks(t, ff, "app.table", "uses_value app.draw")
	wantLinks(t, ff, "app.Painter.width", "uses_value app.SIZE")
	// `this.width` stays the `calls` link the body walk has always made.
	wantLinks(t, ff, "app.Painter.run", "calls app.Painter.width", "uses_value app.Painter.scale")
	wantLinks(t, ff, "app.reads", "uses_value app.Painter.scale", "uses_value app.Painter")
	wantNoLink(t, ff, "app.shadow", "app.SIZE")
	wantNoLink(t, ff, "app.shadow", "app.draw")
	wantNoLink(t, ff, "app.hoisted", "app.SIZE")
	wantNoLink(t, ff, "app.types", "app.Props")
	wantNoLink(t, ff, "app.keys", "app.SIZE")
	wantNoLink(t, ff, "app.keys", "app.draw")
	wantNoLink(t, ff, "app.view", "app.view")
}

func TestUsesLinks_ModuleLevelKeepsFile(t *testing.T) {
	ff := extractUses(t, usesFiles(`import main, { LIMIT, table, helper, User } from '../lib/a'
import type { Id } from '../lib/a'
export function inside() { helper(); return LIMIT }
register(table, LIMIT)
helper()
let pending: User
export { main }
let cursor = 0
;({ at: cursor } = window)
export { other } from '../lib/unrelated'
`), "app/use.tsx")
	wantLinks(t, ff, "app.inside", "calls lib.helper", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app/use.tsx",
		"uses_value lib.table", "uses_value lib.LIMIT", "calls lib.helper", "uses_value lib.main", "uses_value lib.other",
		"uses_value app.cursor")
	// `pending` is its own node, so it is the source.
	wantLinks(t, ff, "app.pending", "uses_type lib.User")
}

func TestUsesLinks_ProvenTargetFile(t *testing.T) {
	ff := extractUses(t, usesFiles(`import { User, LIMIT } from '../lib/a'
export function f(u: User) { return LIMIT }
`), "app/use.tsx")
	for _, f := range ff {
		for _, r := range f.Relations {
			if (r.Kind == facts.RelUsesType || r.Kind == facts.RelUsesValue) && r.TargetFile != "lib/a.ts" {
				t.Errorf("%s -> %s: target file %q", f.Name, r.Target, r.TargetFile)
			}
		}
	}
	wantLinks(t, ff, "app.f", "uses_type lib.User", "uses_value lib.LIMIT")
}

// fileReferences is everything a file references: the links of its module-level
// code (on the file fact) and of its declarations. Older reference tests ask
// "does this file reference X", which spans both.
func fileReferences(ff []facts.Fact, file string) facts.Fact {
	out := facts.Fact{Kind: facts.KindFileRef, Name: file, File: file}
	found := false
	for _, f := range ff {
		if f.File != file {
			continue
		}
		found = found || f.Kind == facts.KindFileRef
		for _, r := range f.Relations {
			if facts.IsReferenceRelation(r.Kind) {
				out.Relations = append(out.Relations, r)
			}
		}
	}
	if !found {
		return facts.Fact{}
	}
	return out
}

// A declaration whose extent is not certain (it has no end_line) may not
// contain what its error-recovered tree says it does, so the file link stays.
func TestUsesLinks_UncertainExtentKeepsFile(t *testing.T) {
	ff := extractUses(t, usesFiles(`import { LIMIT } from '../lib/a'
export function broken() { const a = ; return LIMIT }
`), "app/use.tsx")
	for _, f := range ff {
		if f.Name == "app.broken" && f.EndLine != 0 {
			t.Fatal("fixture must yield a declaration without end_line")
		}
	}
	wantLinks(t, ff, "app.broken", "uses_value lib.LIMIT")
	wantLinks(t, ff, "app/use.tsx", "uses_value lib.LIMIT")
}

// A package's JSX tag is not a neighbour's symbol, and a parameter that hides
// an import is not the import.
func TestUsesLinks_ExternalTagsAndShadowedMembers(t *testing.T) {
	ff := extractUses(t, usesFiles(`import { View } from 'react-native'
import * as RN from 'react-native'
import { LIMIT } from '../lib/a'
export function screen() { return <View><RN.Text /><div /></View> }
export function pick(list: any[]) { return list.some((LIMIT) => LIMIT.id) }
`), "app/use.tsx")
	for _, target := range []string{"app.View", "app.Text", "app.RN.Text", "app.div"} {
		wantNoLink(t, ff, "app.screen", target)
		wantNoLink(t, ff, "app/use.tsx", target)
	}
	wantNoLink(t, ff, "app.pick", "lib.LIMIT")
	wantNoLink(t, ff, "app/use.tsx", "lib.LIMIT")
}

// JavaScript has no types, however an error-recovered tree reads its JSX.
func TestUsesLinks_JavaScriptNeverUsesType(t *testing.T) {
	files := map[string]string{
		"src/screens/home.js":    "export default function HomeScreen() { return null }\n",
		"src/screens/profile.js": "export default function ProfileScreen() { return null }\n",
		"app/screens.js": `import HomeScreen from '../src/screens/home';
import ProfileScreen from '../src/screens/profile';

const Stack = createNativeStackNavigator();

export function Root() {
  return (
    <Stack.Navigator>
      <Stack.Screen name="Home" component={HomeScreen} />
      <Stack.Screen name="Profile" component={ProfileScreen} />
    </Stack.Navigator>
  );
}
`,
	}
	ff := extractUses(t, files, "app/screens.js")
	wantLinks(t, ff, "app.Root", "uses_value src/screens.HomeScreen")
	for _, f := range ff {
		for _, r := range f.Relations {
			if r.Kind == facts.RelUsesType {
				t.Errorf("%s -> %s is uses_type", f.Name, r.Target)
			}
		}
	}
}
