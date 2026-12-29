package tsextractor

import (
	"bytes"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

// declEndLine returns the 1-based, inclusive last line of the declaration node,
// or 0 when the extent is not known for sure. A wrong end is worse than none, so
// a declaration directly followed by a syntax error on its last line has no end,
// and one containing a syntax error has an end only when provenBoundary holds.
//
// The node's own end position is not used: with automatic semicolon insertion
// the grammar can attach a trailing comment to the statement before it. The end
// is that of the last token that is neither a comment nor empty.
func declEndLine(node *sitter.Node, src []byte) int {
	if node == nil || node.IsError() || node.IsMissing() {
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
	if node.HasError() && !provenBoundary(node, src) {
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

// provenBoundary reports whether a declaration with a syntax error still has a
// certain end. Error recovery can hand a declaration a closing brace that belongs
// to a later one, so all of this must hold:
//   - it closes with a real `}` (optionally then `)` or `;`) of a block whose
//     `{` is real too, and every error lies between those two braces;
//   - no ancestor is an error or lacks its closer, and what follows is not an error;
//   - read as tokens, without the parser, the two braces match each other;
//   - the source is laid out accordingly: see closesItsIndent.
func provenBoundary(node *sitter.Node, src []byte) bool {
	brace := closingBrace(node)
	if brace == nil {
		return false
	}
	body := brace.Parent()
	if body == nil || body.IsError() {
		return false
	}
	var open *sitter.Node
	for _, c := range allChildren(body) {
		if c.Kind() == "{" && !c.IsMissing() {
			open = &c
			break
		}
	}
	if open == nil || !errorsWithin(node, open.EndByte(), brace.StartByte()) {
		return false
	}
	for n := node; n.Parent() != nil; n = n.Parent() {
		parent := n.Parent()
		if parent.IsError() {
			return false
		}
		if lacksCloser(parent) {
			return false
		}
		sib := n.NextSibling()
		for sib != nil && !sib.IsError() && sib.IsExtra() {
			sib = sib.NextSibling()
		}
		if sib != nil && sib.IsError() {
			return false
		}
	}
	// Only the declaration's own lines are read, so many such declarations in one
	// file stay linear.
	from := node.StartByte() - node.StartPosition().Column
	to := uint(len(src))
	if n := bytes.IndexByte(src[brace.EndByte():], '\n'); n >= 0 {
		to = brace.EndByte() + uint(n)
	}
	lines := bytes.Split(src[from:to], []byte("\n"))
	return closesItsIndent(lines, int(brace.StartPosition().Row-node.StartPosition().Row)) &&
		bracketsMatch(src[open.StartByte():brace.EndByte()])
}

// lacksCloser reports whether node's final token is MISSING.
func lacksCloser(node *sitter.Node) bool {
	cursor := node.Walk()
	defer cursor.Close()
	return cursor.GotoLastChild() && cursor.Node().IsMissing()
}

// allChildren lists node's children in one pass; Child(i) is linear in i.
func allChildren(node *sitter.Node) []sitter.Node {
	cursor := node.Walk()
	defer cursor.Close()
	return node.Children(cursor)
}

// closingBrace is the `}` that ends node, ignoring any `)` and `;` after it.
func closingBrace(node *sitter.Node) *sitter.Node {
	for i := int(node.ChildCount()) - 1; i >= 0; i-- {
		c := node.Child(uint(i))
		if c.IsExtra() {
			continue
		}
		if c.IsError() {
			return nil
		}
		switch {
		case c.Kind() == ";" || c.Kind() == ")":
			continue
		case c.IsMissing():
			return nil
		case c.Kind() == "}":
			return c
		}
		return closingBrace(c)
	}
	return nil
}

// errorsWithin reports whether every error and missing token under node lies
// inside [from, to].
func errorsWithin(node *sitter.Node, from, to uint) bool {
	if node.IsError() || node.IsMissing() {
		return node.StartByte() >= from && node.EndByte() <= to
	}
	if !node.HasError() {
		return true
	}
	for _, c := range allChildren(node) {
		if !errorsWithin(&c, from, to) {
			return false
		}
	}
	return true
}

// closesItsIndent reports whether lines[0..last] read as one
// block: last begins with `}` at the indentation of first, and every code line
// between them is indented deeper, or continues the signature (`}: Props) {`).
// A declaration swallowed by the error would show its header at that indentation.
func closesItsIndent(lines [][]byte, last int) bool {
	if last <= 0 || last >= len(lines) {
		return false
	}
	indentOf := func(line []byte) []byte { return line[:len(line)-len(bytes.TrimLeft(line, " \t"))] }
	indent := indentOf(lines[0])
	for i := 1; i <= last; i++ {
		text := bytes.TrimSpace(lines[i])
		own := indentOf(lines[i])
		if i == last {
			return bytes.Equal(own, indent) && bytes.HasPrefix(text, []byte("}"))
		}
		if len(text) == 0 || len(own) > len(indent) && bytes.HasPrefix(own, indent) {
			continue
		}
		if bytes.HasPrefix(text, []byte("//")) || bytes.HasPrefix(text, []byte("/*")) || text[0] == '*' {
			continue
		}
		if !bytes.Equal(own, indent) || !signatureContinues(text) {
			return false
		}
	}
	return false
}

func signatureContinues(text []byte) bool {
	if string(text) == "{" {
		return true
	}
	if !bytes.ContainsRune([]byte(")}]>"), rune(text[0])) {
		return false
	}
	for _, opener := range []string{"{", "(", "[", "<", "=>"} {
		if bytes.HasSuffix(text, []byte(opener)) {
			return true
		}
	}
	return false
}

// bracketsMatch reports whether block, from `{` to `}`, is bracket-balanced with
// its first and last tokens closing each other. An unterminated template or
// comment swallows the final brace and fails, and so does a string or regex cut
// off at its line end. JSX closers are blanked first so the lexer does not read
// them as regular expressions; a block where that blanking would touch a comment
// delimiter is declined.
func bracketsMatch(block []byte) bool {
	for _, delimiter := range []string{"</*", "<//", "*/>", "//>"} {
		if bytes.Contains(block, []byte(delimiter)) {
			return false
		}
	}
	code := bytes.ReplaceAll(block, []byte("</"), []byte("< "))
	code = bytes.ReplaceAll(code, []byte("/>"), []byte(" >"))
	tokens := lexTypeScriptForParser(code)
	var open []byte
	for i, token := range tokens {
		if token.kind == 'u' {
			return false
		}
		if token.kind != 'p' {
			continue
		}
		switch token.text {
		case "{", "(", "[":
			open = append(open, token.text[0])
		case "}", ")", "]":
			want := map[string]byte{"}": '{', ")": '(', "]": '['}[token.text]
			if len(open) == 0 || open[len(open)-1] != want {
				return false
			}
			open = open[:len(open)-1]
			if len(open) == 0 {
				return i == len(tokens)-1 && token.end == len(code)
			}
		}
	}
	return false
}
