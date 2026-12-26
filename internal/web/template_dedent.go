package web

import (
	"bytes"
	"fmt"
	"html/template"
	"text/template/parse"
)

type wsTag uint8

const (
	wsTagNone wsTag = iota
	wsTagPreOpen
	wsTagPreBody
	wsTagTextareaOpen
	wsTagTextareaBody
)

type wsGuardState struct {
	tag       wsTag
	quote     byte
	inComment bool
}

func (s wsGuardState) inBody() bool {
	return s.tag == wsTagPreBody || s.tag == wsTagTextareaBody
}

func (s wsGuardState) bodyTagName() string {
	switch s.tag {
	case wsTagPreBody:
		return "pre"
	case wsTagTextareaBody:
		return "textarea"
	default:
		return ""
	}
}

// dedentTemplateSet normalizes indentation inside parse.TextNode elements of
// every defined template in t by stripping leading spaces and tabs after each
// newline ("\n[ \t]+" -> "\n"). The newline itself is always preserved so
// inline sibling spacing (such as "</a>\n<a>") remains layout-neutral.
//
// It must be called once right after parsing and before the first Execute.
// It never modifies {{...}} action nodes. It panics if any newline or carriage
// return appears inside a <pre> or <textarea> element body (case-insensitive).
func dedentTemplateSet(t *template.Template) {
	if t == nil {
		return
	}
	seen := make(map[*parse.Tree]struct{})
	for _, tmpl := range t.Templates() {
		if tmpl == nil || tmpl.Tree == nil || tmpl.Tree.Root == nil {
			continue
		}
		if _, ok := seen[tmpl.Tree]; ok {
			continue
		}
		seen[tmpl.Tree] = struct{}{}
		walkDedentNode(tmpl.Name(), tmpl.Tree.Root, wsGuardState{})
	}
}

func walkDedentNode(tmplName string, node parse.Node, state wsGuardState) wsGuardState {
	if node == nil {
		return state
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return state
		}
		for _, child := range n.Nodes {
			state = walkDedentNode(tmplName, child, state)
		}
		return state
	case *parse.TextNode:
		if n == nil || len(n.Text) == 0 {
			return state
		}
		dedented, next := dedentTextNode(tmplName, n.Text, state)
		n.Text = dedented
		return next
	case *parse.IfNode:
		if n == nil {
			return state
		}
		return walkDedentBranch(tmplName, &n.BranchNode, state)
	case *parse.RangeNode:
		if n == nil {
			return state
		}
		after := walkDedentBranch(tmplName, &n.BranchNode, state)
		if after.inBody() && n.List != nil {
			// Verify loop-carried open <pre>/<textarea> does not wrap a newline on subsequent iterations.
			_ = walkDedentNode(tmplName, n.List, after)
		}
		return after
	case *parse.WithNode:
		if n == nil {
			return state
		}
		return walkDedentBranch(tmplName, &n.BranchNode, state)
	case *parse.TemplateNode, *parse.ActionNode, *parse.CommentNode, *parse.BreakNode, *parse.ContinueNode:
		return state
	default:
		return state
	}
}

func walkDedentBranch(tmplName string, b *parse.BranchNode, state wsGuardState) wsGuardState {
	listState := state
	if b.List != nil {
		listState = walkDedentNode(tmplName, b.List, state)
	}
	elseState := state
	if b.ElseList != nil {
		elseState = walkDedentNode(tmplName, b.ElseList, state)
	}
	return mergeGuardState(listState, elseState)
}

func mergeGuardState(a, b wsGuardState) wsGuardState {
	switch {
	case a.inBody():
		return a
	case b.inBody():
		return b
	case a.tag != wsTagNone:
		return a
	case b.tag != wsTagNone:
		return b
	case a.inComment:
		return a
	case b.inComment:
		return b
	default:
		return wsGuardState{}
	}
}

func dedentTextNode(tmplName string, src []byte, state wsGuardState) ([]byte, wsGuardState) {
	var out []byte
	emit := func(from, to int) {
		if out != nil {
			out = append(out, src[from:to]...)
		}
	}

	i := 0
	for i < len(src) {
		b := src[i]

		if state.inBody() {
			if b == '\n' || b == '\r' {
				panic(fmt.Sprintf("dedentTemplateSet: template %q contains newline inside <%s> element", tmplName, state.bodyTagName()))
			}
			if b == '<' && i+1 < len(src) && src[i+1] == '/' {
				target := state.bodyTagName()
				if end, ok := matchCloseTag(src, i+2, target); ok {
					state.tag = wsTagNone
					emit(i, end)
					i = end
					continue
				}
			}
			emit(i, i+1)
			i++
			continue
		}

		if state.inComment {
			if b == '-' && bytes.HasPrefix(src[i:], []byte("-->")) {
				state.inComment = false
				emit(i, i+3)
				i += 3
				continue
			}
		} else if state.tag == wsTagPreOpen || state.tag == wsTagTextareaOpen {
			if state.quote != 0 {
				if b == state.quote {
					state.quote = 0
				}
			} else if b == '"' || b == '\'' {
				state.quote = b
			} else if b == '>' {
				if state.tag == wsTagPreOpen {
					state.tag = wsTagPreBody
				} else {
					state.tag = wsTagTextareaBody
				}
			}
		} else if b == '<' {
			if bytes.HasPrefix(src[i:], []byte("<!--")) {
				state.inComment = true
				emit(i, i+4)
				i += 4
				continue
			}
			if end, ok := matchOpenTag(src, i+1, "pre"); ok {
				state.tag = wsTagPreOpen
				state.quote = 0
				emit(i, end)
				i = end
				continue
			}
			if end, ok := matchOpenTag(src, i+1, "textarea"); ok {
				state.tag = wsTagTextareaOpen
				state.quote = 0
				emit(i, end)
				i = end
				continue
			}
		}

		if b == '\n' && state.quote == 0 {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
				j++
			}
			if j > i+1 {
				if out == nil {
					out = make([]byte, i+1, len(src))
					copy(out, src[:i+1])
				} else {
					out = append(out, '\n')
				}
				i = j
				continue
			}
		}

		emit(i, i+1)
		i++
	}

	if out != nil {
		return out, state
	}
	return src, state
}

// matchOpenTag reports whether src[pos:] starts with name (lowercase ASCII
// letters) matched case-insensitively followed by end-of-input or a valid HTML
// tag-name terminator.
func matchOpenTag(src []byte, pos int, name string) (int, bool) {
	end := pos + len(name)
	if end > len(src) {
		return 0, false
	}
	for i := 0; i < len(name); i++ {
		if src[pos+i]|0x20 != name[i] {
			return 0, false
		}
	}
	if end < len(src) {
		c := src[end]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\f' && c != '>' && c != '/' {
			return 0, false
		}
	}
	return end, true
}

// matchCloseTag reports whether src[pos:] starts with name (lowercase ASCII
// letters) matched case-insensitively followed by optional ASCII whitespace
// and '>'. It returns the index immediately after '>'.
func matchCloseTag(src []byte, pos int, name string) (int, bool) {
	end := pos + len(name)
	if end > len(src) {
		return 0, false
	}
	for i := 0; i < len(name); i++ {
		if src[pos+i]|0x20 != name[i] {
			return 0, false
		}
	}
	j := end
	for j < len(src) {
		c := src[j]
		if c == '>' {
			return j + 1, true
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\f' {
			return 0, false
		}
		j++
	}
	return 0, false
}
