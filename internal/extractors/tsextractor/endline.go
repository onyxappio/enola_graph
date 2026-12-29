package tsextractor

import sitter "github.com/tree-sitter/go-tree-sitter"

// declEndLine returns the 1-based, inclusive last line of the declaration node,
// or 0 when the extent is not known for sure. The rule: a declaration that
// contains a syntax error, or has one after it on its closing line, has no end.
// Error recovery is not trusted to find a boundary, even across grammar gaps on
// valid TypeScript.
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

// endThroughSemicolon extends end, the end of node, to a semicolon that
// TypeScript counts as part of the same declaration but the grammar leaves
// outside node: a class field's, or an `export default` value's statement. Comments and
// blank lines may separate them. It returns 0 when that is not certain.
func endThroughSemicolon(node *sitter.Node, end int) int {
	if end == 0 {
		return 0
	}
	next := node.NextSibling()
	for next != nil && !next.IsError() && next.IsExtra() {
		next = next.NextSibling()
	}
	switch {
	case next == nil:
		return end
	case next.IsError() || next.IsMissing():
		return 0
	case next.Kind() != ";":
		return end
	}
	row := next.StartPosition().Row
	if errorFollows(next, row) {
		return 0
	}
	return int(row) + 1
}

// errorFollows reports a syntax error in anything after node that starts on the
// given row. It may hang off an ancestor: `export function f() {} }` puts it
// beside the export statement, not beside the function.
func errorFollows(node *sitter.Node, row uint) bool {
	for n := node; n.Parent() != nil; n = n.Parent() {
		// Most files have no error at all: do not walk their siblings.
		if !n.Parent().HasError() {
			continue
		}
		for sib := n.NextSibling(); sib != nil; sib = sib.NextSibling() {
			if sib.StartPosition().Row != row {
				return false
			}
			if sib.HasError() || sib.IsError() || sib.IsMissing() {
				return true
			}
		}
	}
	return false
}

// allChildren lists node's children in one pass; Child(i) is linear in i.
func allChildren(node *sitter.Node) []sitter.Node {
	cursor := node.Walk()
	defer cursor.Close()
	return node.Children(cursor)
}
