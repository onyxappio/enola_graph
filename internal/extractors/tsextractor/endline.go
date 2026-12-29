package tsextractor

import (
	"bytes"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

// declEndLine returns the 1-based, inclusive last line of the declaration node,
// or 0 when the extent is not known for sure. A wrong end is worse than none, so
// a declaration containing a syntax error, or directly followed by one on its
// last line, has no end.
//
// The node's own end position is not used: with automatic semicolon insertion
// the grammar can attach a trailing comment to the statement before it. The end
// is that of the last token that is neither a comment nor empty.
func declEndLine(node *sitter.Node) int {
	if node == nil || node.HasError() {
		return 0
	}
	last := node
	for {
		var next *sitter.Node
		for i := int(last.ChildCount()) - 1; i >= 0; i-- {
			c := last.Child(uint(i))
			if c.IsExtra() || c.StartByte() == c.EndByte() {
				continue
			}
			next = c
			break
		}
		if next == nil {
			break
		}
		last = next
	}
	end := last.EndPosition()
	if errorFollows(node, end.Row) {
		return 0
	}
	line := int(end.Row) + 1
	if end.Column == 0 {
		line--
	}
	if line < int(node.StartPosition().Row)+1 {
		return 0
	}
	return line
}

// errorFollows reports a syntax error right after node on the given row. The
// error may hang off an ancestor: `export function f() {} }` puts it beside the
// export statement, not beside the function.
func errorFollows(node *sitter.Node, row uint) bool {
	for n := node; n != nil; n = n.Parent() {
		sib := n.NextSibling()
		for sib != nil && !sib.IsError() && sib.IsExtra() {
			sib = sib.NextSibling()
		}
		if sib != nil {
			return sib.IsError() && sib.StartPosition().Row == row
		}
	}
	return false
}

// endLines finds declaration ends in one parsed file. A declaration with a syntax
// error gets an end only if every error in it is one of the tree-sitter grammar
// gaps on valid TypeScript that knownGapsRepaired removes: the file is parsed once
// more with those removed, and the declaration must then have no error at all.
type endLines struct {
	root     *sitter.Node
	src      []byte
	file     string
	repaired *sitter.Tree
	tried    bool
}

func (e *endLines) of(node *sitter.Node) int {
	if node == nil || !node.HasError() {
		return declEndLine(node)
	}
	if !e.tried {
		e.tried = true
		e.repaired = reparseKnownGaps(e.root, e.src, e.file)
	}
	if e.repaired == nil {
		return 0
	}
	// Repairs keep every byte offset, so the declaration is found where it was.
	start, kind := node.StartByte(), node.Kind()
	for n := e.repaired.RootNode().DescendantForByteRange(start, start+1); n != nil; n = n.Parent() {
		if n.StartByte() == start && n.Kind() == kind {
			return declEndLine(n)
		}
	}
	return 0
}

func (e *endLines) close() {
	if e.repaired != nil {
		e.repaired.Close()
	}
}

func reparseKnownGaps(root *sitter.Node, src []byte, file string) *sitter.Tree {
	repaired := knownGapsRepaired(root, src)
	if bytes.Equal(repaired, src) {
		return nil
	}
	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(root.Language()); err != nil {
		return nil
	}
	return parseSourceForFile(parser, repaired, file)
}

// knownGapsRepaired returns src with the closed list of grammar gaps removed,
// byte for byte in place. Each is found by its parse node, so comments and
// strings are never touched:
//
//   - `import("x")` in a type becomes a plain name;
//   - the type arguments of a tagged template (sql<Row[]>`...`) are blanked;
//   - in `i < unique.length` the grammar reads `unique` as the type operator and
//     leaves `unique.` as an error: the name is changed.
func knownGapsRepaired(root *sitter.Node, src []byte) []byte {
	out := bytes.Clone(src)
	var walk func(n *sitter.Node, inType bool)
	walk = func(n *sitter.Node, inType bool) {
		switch n.Kind() {
		case "type_annotation", "type_alias_declaration", "type_arguments":
			inType = true
		case "statement_block":
			inType = false
		case "call_expression":
			if fn := n.ChildByFieldName("function"); inType && fn != nil && fn.Kind() == "import" && !n.HasError() {
				blank(out[n.StartByte():n.EndByte()])
				out[n.StartByte()] = '_'
				return
			}
		case "instantiation_expression":
			types := n.ChildByFieldName("type_arguments")
			rest := bytes.TrimLeft(src[n.EndByte():], " \t\r\n")
			// The error the grammar reports for this gap sits beside n, so n's
			// own type arguments must be clean unless they hold an import type.
			if types != nil && len(rest) > 0 && rest[0] == '`' &&
				(!types.HasError() || bytes.Contains(src[types.StartByte():types.EndByte()], []byte("import("))) {
				blank(out[types.StartByte():types.EndByte()])
				return
			}
		case "ERROR":
			if parent := n.Parent(); parent != nil && parent.Kind() == "binary_expression" && string(src[n.StartByte():n.EndByte()]) == "unique." {
				out[n.StartByte()] = '_'
			}
		}
		for _, c := range allChildren(n) {
			walk(&c, inType)
		}
	}
	walk(root, false)
	return out
}

func blank(b []byte) {
	for i := range b {
		if b[i] != '\n' && b[i] != '\r' {
			b[i] = ' '
		}
	}
}

// allChildren lists node's children in one pass; Child(i) is linear in i.
func allChildren(node *sitter.Node) []sitter.Node {
	cursor := node.Walk()
	defer cursor.Close()
	return node.Children(cursor)
}
