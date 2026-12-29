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
