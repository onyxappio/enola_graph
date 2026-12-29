package tsextractor

import sitter "github.com/tree-sitter/go-tree-sitter"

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
