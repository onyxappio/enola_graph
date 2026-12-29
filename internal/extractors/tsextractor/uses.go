package tsextractor

import (
	"sort"
	"strings"

	"github.com/enola-labs/enola/internal/extractors/tsutil"
	"github.com/enola-labs/enola/internal/facts"
	sitter "github.com/tree-sitter/go-tree-sitter"
)

// Element-level reference links.
//
// The whole-file reference pass (collectTSFileRefs) resolves every name a file
// uses. A use inside a declaration belongs to the innermost declaration that
// emitted a symbol fact; only module-level code leaves the file as the source.
// A file therefore keeps its link to a target only when module-level code uses
// that target, or a declaration of uncertain extent (no end_line) does.

// tsUseKind orders the ways a source can use a target. One link is kept per
// (source, target), and the strongest use names it.
type tsUseKind uint8

const (
	tsUseType tsUseKind = iota
	tsUseValue
	tsUseCall
)

func (k tsUseKind) relation() string {
	switch k {
	case tsUseType:
		return facts.RelUsesType
	case tsUseValue:
		return facts.RelUsesValue
	default:
		return facts.RelCalls
	}
}

type tsUse struct {
	pos          uint // byte offset of the reference
	target, file string
	kind         tsUseKind
	only         string // the one bound name this use belongs to, when a destructuring binds several
}

// tsDeclSpan is the byte range of a declaration that emitted a symbol fact.
type tsDeclSpan struct {
	start, end uint
	name       string // fact name
	line       int    // fact line
}

type tsDeclSpans struct{ all []tsDeclSpan }

func (ctx *extractCtx) addSpan(node *sitter.Node, f facts.Fact) {
	if ctx == nil || ctx.spans == nil || node == nil {
		return
	}
	ctx.spans.all = append(ctx.spans.all, tsDeclSpan{start: node.StartByte(), end: node.EndByte(), name: f.Name, line: f.Line})
}

type tsUseKey struct{ target, file string }

// tsUseSet keeps the strongest use of each target, in first-seen order.
type tsUseSet struct {
	order []tsUseKey
	kinds map[tsUseKey]tsUseKind
}

func (s *tsUseSet) add(k tsUseKey, kind tsUseKind) {
	if s.kinds == nil {
		s.kinds = map[tsUseKey]tsUseKind{}
	}
	old, seen := s.kinds[k]
	if !seen {
		s.order = append(s.order, k)
	}
	if !seen || kind > old {
		s.kinds[k] = kind
	}
}

// attributeUses adds each use made inside a declaration to that declaration's
// fact and returns the module-level uses, plus every target a declaration used.
func attributeUses(elements []facts.Fact, spans []tsDeclSpan, uses []tsUse) (module tsUseSet, inElements map[tsUseKey]bool) {
	inElements = map[tsUseKey]bool{}
	type factKey struct {
		name string
		line int
	}
	index := map[factKey]int{}
	for i := range elements {
		if elements[i].Kind != facts.KindSymbol {
			continue
		}
		k := factKey{elements[i].Name, elements[i].Line}
		if _, ok := index[k]; !ok {
			index[k] = i
		}
	}

	spans = append([]tsDeclSpan(nil), spans...)
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	uses = append([]tsUse(nil), uses...)
	sort.SliceStable(uses, func(i, j int) bool { return uses[i].pos < uses[j].pos })

	perFact := map[int]*tsUseSet{}
	var factOrder []int
	// Declarations nest properly, so the open ones form a stack. Entries with one
	// range are the names a single destructuring declares; all of them use it.
	var open [][]tsDeclSpan
	next := 0
	for _, u := range uses {
		for next < len(spans) && spans[next].start <= u.pos {
			s := spans[next]
			next++
			for len(open) > 0 && open[len(open)-1][0].end <= s.start {
				open = open[:len(open)-1]
			}
			if n := len(open); n > 0 && open[n-1][0].start == s.start && open[n-1][0].end == s.end {
				open[n-1] = append(open[n-1], s)
				continue
			}
			open = append(open, []tsDeclSpan{s})
		}
		for len(open) > 0 && open[len(open)-1][0].end <= u.pos {
			open = open[:len(open)-1]
		}
		key := tsUseKey{u.target, u.file}
		attributed, certain := false, true
		if len(open) > 0 {
			for _, s := range open[len(open)-1] {
				i, ok := index[factKey{s.name, s.line}]
				if !ok || (u.only != "" && len(open[len(open)-1]) > 1 && !strings.HasSuffix(s.name, "."+u.only)) {
					continue
				}
				attributed = true
				certain = certain && elements[i].EndLine > 0
				if elements[i].Name == u.target && (u.file == "" || u.file == elements[i].File) {
					continue // recursion and self-reference are not links
				}
				set := perFact[i]
				if set == nil {
					set = &tsUseSet{}
					perFact[i] = set
					factOrder = append(factOrder, i)
				}
				set.add(key, u.kind)
			}
		}
		if attributed {
			inElements[key] = true
			if certain {
				continue
			}
			// The error-recovered range may cover module-level code.
		}
		module.add(key, u.kind)
	}

	sort.Ints(factOrder)
	for _, i := range factOrder {
		addUseRelations(&elements[i], perFact[i])
	}
	return module, inElements
}

// addUseRelations appends the links f does not already have.
func addUseRelations(f *facts.Fact, set *tsUseSet) {
	linked := map[string][]int{}
	for i, r := range f.Relations {
		if r.Kind != facts.RelDeclares {
			linked[r.Target] = append(linked[r.Target], i)
		}
	}
	for _, k := range set.order {
		covered := false
		for _, i := range linked[k.target] {
			r := &f.Relations[i]
			if r.TargetFile == "" && k.file != "" && (r.Kind == facts.RelCalls || r.Kind == facts.RelInstantiates) {
				r.TargetFile = k.file // the reference pass proved the file
			}
			// An instantiates or implements link does not stand in for a
			// reference link: consumers of references read calls and uses_*.
			if facts.IsReferenceRelation(r.Kind) && (k.file == "" || r.TargetFile == k.file) {
				covered = true
			}
		}
		if !covered {
			f.Relations = append(f.Relations, facts.Relation{Kind: set.kinds[k].relation(), Target: k.target, TargetFile: k.file})
		}
	}
}

// tsSameFileElements maps a name declared at the top level of this file to the
// symbol fact declaring it, and lists class members by their full name.
func tsSameFileElements(elements []facts.Fact, ctx *extractCtx) (top, members map[string]string) {
	top, members = map[string]string{}, map[string]string{}
	prefix := ctx.dir + "."
	for _, f := range elements {
		if f.Kind != facts.KindSymbol || f.File != ctx.relFile || !strings.HasPrefix(f.Name, prefix) {
			continue
		}
		if f.PropString("receiver") != "" {
			members[f.Name] = f.Name
			continue
		}
		if short := f.Name[len(prefix):]; !strings.Contains(short, ".") {
			top[short] = f.Name
		}
	}
	return top, members
}

// tsIsBindingName reports whether identifier n introduces a name, so it is not
// a use of anything.
func tsIsBindingName(kinds *tsutil.KindTable, n *sitter.Node, up []*sitter.Node) bool {
	if len(up) == 0 {
		return false
	}
	p := up[len(up)-1]
	// `({ a: x } = y)` and `[x] = y` write names declared elsewhere.
	for i := len(up) - 1; i >= 0; i-- {
		switch kindOf(kinds, up[i]) {
		case "object_pattern", "array_pattern", "pair_pattern", "rest_pattern", "object_assignment_pattern", "assignment_pattern":
			continue
		case "assignment_expression":
			if i < len(up)-1 {
				return false
			}
		}
		break
	}
	is := func(field string) bool { return tsSameNode(p.ChildByFieldName(field), n) }
	switch kindOf(kinds, p) {
	case "variable_declarator", "function_declaration", "function_expression", "function_signature",
		"generator_function_declaration", "generator_function", "class_declaration", "abstract_class_declaration",
		"class", "interface_declaration", "type_alias_declaration", "enum_declaration", "internal_module", "module",
		"type_parameter", "index_signature", "mapped_type_clause":
		return is("name")
	case "required_parameter", "optional_parameter":
		return is("pattern")
	case "arrow_function":
		return is("parameter")
	case "assignment_pattern", "object_assignment_pattern":
		return is("left")
	case "for_in_statement":
		return is("left") && p.ChildByFieldName("kind") != nil
	case "pair_pattern":
		return is("value")
	case "array_pattern", "rest_pattern", "infer_type", "namespace_export", "namespace_import":
		return true
	case "export_specifier":
		return is("alias")
	case "jsx_opening_element", "jsx_self_closing_element", "jsx_closing_element":
		return is("name") // handled as a tag
	}
	return false
}

// tsIsTypePosition reports whether n is written as part of a type.
func tsIsTypePosition(kinds *tsutil.KindTable, up []*sitter.Node) bool {
	for i := len(up) - 1; i >= 0; i-- {
		switch kindOf(kinds, up[i]) {
		case "type_annotation", "type_arguments", "type_query", "type_alias_declaration", "interface_body",
			"union_type", "intersection_type", "generic_type", "array_type", "tuple_type", "lookup_type",
			"index_type_query", "function_type", "object_type", "conditional_type", "constraint", "default_type":
			return true
		case "arguments", "statement_block", "variable_declarator", "return_statement", "expression_statement",
			"class_body", "program", "jsx_expression", "pair", "array", "binary_expression":
			return false
		}
	}
	return false
}

// tsInTypeQuery reports whether the node below up is the operand of `typeof`.
func tsInTypeQuery(kinds *tsutil.KindTable, up []*sitter.Node) bool {
	for i := len(up) - 1; i >= 0; i-- {
		switch kindOf(kinds, up[i]) {
		case "type_query":
			return true
		case "member_expression", "instantiation_expression", "subscript_expression":
			continue
		}
		return false
	}
	return false
}

// tsValueUseKind classifies a value expression: called, named by a type, or read.
// up holds n's ancestors, the parent last.
func tsValueUseKind(kinds *tsutil.KindTable, n *sitter.Node, up []*sitter.Node) tsUseKind {
	// Parentheses, `!`, `as` and `satisfies` leave the callee what it was.
	callee, above := n, up
	for len(above) > 0 && (tsIsTransparent(kinds, above[len(above)-1], callee) || tsIsAwaitedGeneric(kinds, above, callee)) {
		callee, above = above[len(above)-1], above[:len(above)-1]
	}
	if len(above) > 0 {
		p := above[len(above)-1]
		switch kindOf(kinds, p) {
		case "call_expression":
			if tsSameNode(p.ChildByFieldName("function"), callee) {
				return tsUseCall
			}
		case "new_expression":
			if tsSameNode(p.ChildByFieldName("constructor"), callee) {
				return tsUseCall
			}
		}
	}
	if tsIsTypePosition(kinds, up) {
		return tsUseType
	}
	return tsUseValue
}

// tsIsTransparent reports whether wrapper evaluates to its operand n.
func tsIsTransparent(kinds *tsutil.KindTable, wrapper, n *sitter.Node) bool {
	switch kindOf(kinds, wrapper) {
	case "parenthesized_expression", "non_null_expression", "as_expression", "satisfies_expression":
		return tsSameNode(tsOperand(kinds, wrapper, false), n)
	case "type_assertion":
		return tsSameNode(tsOperand(kinds, wrapper, true), n)
	}
	return false
}

// tsOperand is the first, or last, named child of n that is not a comment.
func tsOperand(kinds *tsutil.KindTable, n *sitter.Node, last bool) *sitter.Node {
	count := n.NamedChildCount()
	for i := range count {
		j := i
		if last {
			j = count - 1 - i
		}
		if c := n.NamedChild(j); kindOf(kinds, c) != "comment" {
			return c
		}
	}
	return nil
}

// tsIsAwaitedGeneric reports the grammar's reading of `await f<T>()`, which
// calls the await expression. A real `(await f)<T>()` is parenthesized.
func tsIsAwaitedGeneric(kinds *tsutil.KindTable, above []*sitter.Node, n *sitter.Node) bool {
	if len(above) < 2 {
		return false
	}
	wrapper, call := above[len(above)-1], above[len(above)-2]
	return kindOf(kinds, wrapper) == "await_expression" && tsSameNode(tsOperand(kinds, wrapper, false), n) &&
		kindOf(kinds, call) == "call_expression" && tsSameNode(call.ChildByFieldName("function"), wrapper) &&
		call.ChildByFieldName("type_arguments") != nil
}

// tsModuleNames lists the names this file itself declares at its top level, per
// space. Each hides an import in its own space only. A require or dynamic
// import declarator is an import binding, not one of them.
func tsModuleNames(kinds *tsutil.KindTable, root *sitter.Node, src []byte) (values, types map[string]bool) {
	values, types = map[string]bool{}, map[string]bool{}
	var declare func(n *sitter.Node)
	declare = func(n *sitter.Node) {
		switch kindOf(kinds, n) {
		case "export_statement", "ambient_declaration", "expression_statement":
			for i := range n.NamedChildCount() {
				declare(n.NamedChild(i))
			}
		case "lexical_declaration", "variable_declaration":
			for i := range n.NamedChildCount() {
				d := n.NamedChild(i)
				value := d.ChildByFieldName("value")
				if _, ok := literalRequireSpecifier(kinds, value, src); ok {
					continue
				}
				if _, ok := awaitedOrRequireImportSpecifier(kinds, value, src); ok {
					continue
				}
				for _, name := range tsPatternBindingNames(kinds, d, src) {
					values[name] = true
				}
			}
		case "internal_module", "module", "function_signature":
			if id := n.ChildByFieldName("name"); id != nil {
				values[nodeText(id, src)] = true
				if kindOf(kinds, n) != "function_signature" {
					types[nodeText(id, src)] = true
				}
			}
		default:
			for _, name := range tsDeclLexicalNames(kinds, n, src) {
				values[name] = true
			}
			for _, name := range tsDeclTypeNames(kinds, n, src) {
				types[name] = true
			}
		}
	}
	for i := range root.ChildCount() {
		declare(root.Child(i))
	}
	return values, types
}

// tsAddOverloadSpans gives each overload signature to the implementation that
// directly follows it, when that implementation is the only one of its name in
// the same body. Anything else keeps its uses on the file. bodies are the ones
// the reference walk saw a signature in.
func tsAddOverloadSpans(kinds *tsutil.KindTable, bodies []*sitter.Node, src []byte, spans *tsDeclSpans) {
	if spans == nil || len(bodies) == 0 {
		return
	}
	byStart := map[uint][]tsDeclSpan{}
	for _, s := range spans.all {
		byStart[s.start] = append(byStart[s.start], s)
	}
	// declaration unwraps n to a signature or implementation and names it.
	declaration := func(n *sitter.Node) (decl *sitter.Node, key string, signature bool) {
		if kindOf(kinds, n) == "export_statement" {
			for i := range n.NamedChildCount() {
				switch kindOf(kinds, n.NamedChild(i)) {
				case "function_signature", "function_declaration":
					n = n.NamedChild(i)
				}
			}
		}
		switch kindOf(kinds, n) {
		case "function_signature", "method_signature":
			signature = true
		case "function_declaration", "method_definition":
		default:
			return nil, "", false
		}
		name := n.ChildByFieldName("name")
		if name == nil {
			return nil, "", false
		}
		key = nodeText(name, src)
		if hasChildKind(kinds, n, "static") {
			key = "static " + key
		}
		return n, key, signature
	}
	seen := map[uint]bool{}
	for _, n := range bodies {
		if seen[n.StartByte()] {
			continue
		}
		seen[n.StartByte()] = true
		implementations := map[string]int{}
		for i := range n.NamedChildCount() {
			if d, key, signature := declaration(n.NamedChild(i)); d != nil && !signature {
				implementations[key]++
			}
		}
		var pending []*sitter.Node
		pendingKey := ""
		for i := range n.NamedChildCount() {
			child := n.NamedChild(i)
			if kindOf(kinds, child) == "comment" {
				continue
			}
			d, key, signature := declaration(child)
			if key != pendingKey {
				pending, pendingKey = nil, key
			}
			if d == nil {
				continue
			}
			if signature {
				pending = append(pending, d)
				continue
			}
			if implementations[key] == 1 {
				for _, s := range byStart[d.StartByte()] {
					for _, p := range pending {
						spans.all = append(spans.all, tsDeclSpan{start: p.StartByte(), end: p.EndByte(), name: s.name, line: s.line})
					}
				}
			}
			pending = nil
		}
	}
}

// tsExportIsTypeOnly reports `export type {…}` or `export {type X}` for spec.
func tsExportIsTypeOnly(kinds *tsutil.KindTable, stmt, spec *sitter.Node, src []byte) bool {
	for i := range stmt.ChildCount() {
		ch := stmt.Child(i)
		if kindOf(kinds, ch) == "export_clause" {
			break
		}
		if nodeText(ch, src) == "type" {
			return true
		}
	}
	return importSpecifierIsTypeOnly(kinds, spec, src)
}

// tsLiteralModule returns the specifier of `import('x')` or `require('x')`,
// looking through await, parentheses and type assertions.
func tsLiteralModule(kinds *tsutil.KindTable, n *sitter.Node, src []byte) (specifier string, require, ok bool) {
	for n != nil {
		switch kindOf(kinds, n) {
		case "await_expression", "parenthesized_expression", "as_expression", "satisfies_expression", "non_null_expression":
			n = n.NamedChild(0)
			continue
		case "call_expression":
			fn, args := n.ChildByFieldName("function"), n.ChildByFieldName("arguments")
			if fn == nil || args == nil || args.NamedChildCount() != 1 {
				return "", false, false
			}
			name := nodeText(fn, src)
			arg := args.NamedChild(0)
			if (name != "import" && name != "require") || kindOf(kinds, arg) != "string" {
				return "", false, false
			}
			return strings.Trim(nodeText(arg, src), `"'`), name == "require", true
		}
		return "", false, false
	}
	return "", false, false
}

// tsThenImport returns the specifier and the parameter pattern of a callback
// passed to `import('x').then(...)`.
func tsThenImport(kinds *tsutil.KindTable, fn *sitter.Node, up []*sitter.Node, src []byte) (string, *sitter.Node, bool) {
	if len(up) < 2 {
		return "", nil, false
	}
	args, call := up[len(up)-1], up[len(up)-2]
	if kindOf(kinds, args) != "arguments" || !tsSameNode(args.NamedChild(0), fn) {
		return "", nil, false
	}
	if kindOf(kinds, call) != "call_expression" {
		return "", nil, false
	}
	callee := call.ChildByFieldName("function")
	if callee == nil || kindOf(kinds, callee) != "member_expression" {
		return "", nil, false
	}
	if prop := callee.ChildByFieldName("property"); prop == nil || nodeText(prop, src) != "then" {
		return "", nil, false
	}
	spec, require, ok := tsLiteralModule(kinds, callee.ChildByFieldName("object"), src)
	if !ok || require {
		return "", nil, false
	}
	if p := fn.ChildByFieldName("parameter"); p != nil {
		return spec, p, true
	}
	params := fn.ChildByFieldName("parameters")
	if params == nil || params.NamedChildCount() == 0 {
		return "", nil, false
	}
	pattern := params.NamedChild(0).ChildByFieldName("pattern")
	return spec, pattern, pattern != nil
}

// tsTypeBindings lists the type names a node introduces for its own subtree:
// type parameters, `infer` names and mapped-type keys.
func tsTypeBindings(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	var names []string
	add := func(id *sitter.Node) {
		if id != nil {
			names = append(names, nodeText(id, src))
		}
	}
	switch kind := kindOf(kinds, n); kind {
	case "function_declaration", "function_expression", "generator_function_declaration", "generator_function",
		"arrow_function", "method_definition", "method_signature", "abstract_method_signature", "function_signature",
		"call_signature", "construct_signature", "function_type", "constructor_type",
		"class_declaration", "abstract_class_declaration", "class", "interface_declaration", "type_alias_declaration":
		if params := n.ChildByFieldName("type_parameters"); params != nil {
			for i := range params.NamedChildCount() {
				add(params.NamedChild(i).ChildByFieldName("name"))
			}
		}
	case "index_signature":
		if clause := findChildByKind(kinds, n, "mapped_type_clause"); clause != nil {
			add(clause.ChildByFieldName("name"))
		}
	case "conditional_type":
		var walk func(*sitter.Node)
		walk = func(c *sitter.Node) {
			if c == nil {
				return
			}
			if kindOf(kinds, c) == "infer_type" && c.NamedChildCount() > 0 {
				add(c.NamedChild(0))
			}
			for i := range c.NamedChildCount() {
				walk(c.NamedChild(i))
			}
		}
		walk(n.ChildByFieldName("right"))
	}
	return names
}

// tsHoistedVarNames lists the `var` names a function body declares in any of
// its blocks; they are in scope for the whole function.
func tsHoistedVarNames(kinds *tsutil.KindTable, fn *sitter.Node, src []byte) []string {
	var names []string
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		for i := range n.NamedChildCount() {
			c := n.NamedChild(i)
			switch kind := kindOf(kinds, c); {
			case tsIsFunctionLike(kind):
			case kind == "variable_declaration":
				names = append(names, tsDeclLexicalNames(kinds, c, src)...)
				walk(c)
			case kind == "for_in_statement":
				if k := c.ChildByFieldName("kind"); k != nil && nodeText(k, src) == "var" {
					names = append(names, tsPatternBindingNames(kinds, c.ChildByFieldName("left"), src)...)
				}
				walk(c)
			default:
				walk(c)
			}
		}
	}
	walk(fn)
	return names
}
