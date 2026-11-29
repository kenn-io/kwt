package template

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	texttemplate "text/template"
	"text/template/parse"

	"mvdan.cc/sh/v3/syntax"
)

// RenderShellCommands renders template outputs as shell data. Outputs are supported
// in arguments, assignments, redirections, for-in words, and case words,
// including within $(...) commands. Executable names and structural positions
// are deliberately rejected.
func RenderShellCommands(commands []string, data *TemplateData) []RenderedCommand {
	results := make([]RenderedCommand, 0, len(commands))
	for _, src := range commands {
		results = append(results, renderShellCommand(src, data))
	}
	return results
}

func renderShellCommand(src string, data *TemplateData) RenderedCommand {
	fail := func(err error) RenderedCommand {
		return RenderedCommand{Source: src, Err: fmt.Errorf("shell template %q: %w", src, err)}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fail(err)
	}
	prefix := "KWT" + hex.EncodeToString(nonce[:]) + "X"
	if strings.Contains(src, prefix) {
		return fail(fmt.Errorf("marker collision"))
	}
	values := map[string]string{}
	tmpl, err := texttemplate.New("setup").Option("missingkey=error").Funcs(texttemplate.FuncMap{"kwtdata": func(v any) string {
		marker := fmt.Sprintf("%s%dX", prefix, len(values))
		values[marker] = fmt.Sprint(v)
		return marker
	}}).Parse(src)
	if err != nil {
		return fail(err)
	}
	for _, t := range tmpl.Templates() {
		markOutputs(t.Tree.Root)
	}
	var output strings.Builder
	if err := tmpl.Execute(&output, data); err != nil {
		return fail(err)
	}
	rendered := output.String()
	if len(values) == 0 {
		return RenderedCommand{Source: src, Rendered: rendered}
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX), syntax.KeepComments(true)).Parse(strings.NewReader(rendered), "")
	if err != nil {
		return fail(err)
	}
	// The system shell may accept Bash extensions that POSIX parsing treats as
	// literals (such as $[...]). Inspect the superset to reject those contexts.
	file, err = syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true)).Parse(strings.NewReader(rendered), "")
	if err != nil {
		return fail(err)
	}
	type replacement struct {
		start, end int
		value      string
	}
	replacements := map[int]replacement{}
	var stack []syntax.Node
	syntax.Walk(file, func(n syntax.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		var quote byte
		switch n.(type) {
		case *syntax.Lit:
		case *syntax.SglQuoted:
			quote = '\''
		default:
			return true
		}
		start, end := int(n.Pos().Offset()), int(n.End().Offset())
		if start < 0 || end > len(rendered) || start > end {
			return true
		}
		for marker, value := range values {
			at := strings.Index(rendered[start:end], marker)
			if at < 0 {
				continue
			}
			at += start
			// Determine quoting only within the nearest word: a surrounding
			// substitution has its own shell quote context.
			wordIndex := -1
			valid := true
			if q, ok := n.(*syntax.SglQuoted); ok && q.Dollar {
				valid = false
			}
			for i := len(stack) - 2; i >= 0; i-- {
				switch node := stack[i].(type) {
				case *syntax.DblQuoted:
					if node.Dollar {
						valid = false
					}
					if wordIndex < 0 && quote == 0 {
						quote = '"'
					}
				case *syntax.Word:
					if wordIndex < 0 {
						wordIndex = i
					}
				case *syntax.CmdSubst:
					if node.Backquotes {
						valid = false
					}
				case *syntax.ProcSubst, *syntax.ArithmExp, *syntax.ParamExp:
					valid = false
				}
			}
			if wordIndex < 1 {
				valid = false
			} else {
				word := stack[wordIndex].(*syntax.Word)
				switch parent := stack[wordIndex-1].(type) {
				case *syntax.CallExpr:
					validArg := false
					for i, arg := range parent.Args {
						if i > 0 && arg == word {
							validArg = true
						}
					}
					valid = valid && validArg
				case *syntax.Assign:
					valid = valid && parent.Value == word
				case *syntax.Redirect:
					valid = valid && parent.Word == word && (parent.Op == syntax.RdrOut || parent.Op == syntax.AppOut || parent.Op == syntax.RdrIn || parent.Op == syntax.RdrInOut || parent.Op == syntax.RdrClob)
				case *syntax.WordIter:
					valid = valid && containsWord(parent.Items, word)
				case *syntax.CaseClause:
					valid = valid && parent.Word == word
				case *syntax.CaseItem:
					valid = valid && containsWord(parent.Patterns, word)
				default:
					valid = false
				}
			}
			// A backslash adjacent to a marker changes how its first byte is parsed.
			slashes := 0
			for i := at - 1; i >= 0 && rendered[i] == '\\'; i-- {
				slashes++
			}
			if slashes%2 != 0 {
				valid = false
			}
			if !valid {
				continue
			}
			escaped := "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
			if quote == '\'' {
				escaped = strings.ReplaceAll(value, "'", "'\\''")
			}
			if quote == '"' {
				escaped = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`").Replace(value)
			}
			replacements[at] = replacement{at, at + len(marker), escaped}
		}
		return true
	})
	if len(replacements) != len(values) {
		return fail(fmt.Errorf("template output in unsupported shell position"))
	}
	var result strings.Builder
	for i := 0; i < len(rendered); {
		if r, ok := replacements[i]; ok {
			result.WriteString(r.value)
			i = r.end
		} else {
			result.WriteByte(rendered[i])
			i++
		}
	}
	return RenderedCommand{Source: src, Rendered: result.String()}
}

func containsWord(words []*syntax.Word, target *syntax.Word) bool {
	for _, word := range words {
		if word == target {
			return true
		}
	}
	return false
}

func markOutputs(node parse.Node) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				markOutputs(child)
			}
		}
	case *parse.ActionNode:
		if len(n.Pipe.Decl) == 0 {
			n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{NodeType: parse.NodeCommand, Args: []parse.Node{parse.NewIdentifier("kwtdata")}})
		}
	case *parse.IfNode:
		markOutputs(n.List)
		markOutputs(n.ElseList)
	case *parse.RangeNode:
		markOutputs(n.List)
		markOutputs(n.ElseList)
	case *parse.WithNode:
		markOutputs(n.List)
		markOutputs(n.ElseList)
	}
}
