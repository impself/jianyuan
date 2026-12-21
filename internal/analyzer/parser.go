package analyzer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
	c "github.com/tree-sitter/tree-sitter-c/bindings/go"
	cpp "github.com/tree-sitter/tree-sitter-cpp/bindings/go"
	golang "github.com/tree-sitter/tree-sitter-go/bindings/go"
	java "github.com/tree-sitter/tree-sitter-java/bindings/go"
	python "github.com/tree-sitter/tree-sitter-python/bindings/go"
)

func sourceLanguage(name string) string {
	ext := path.Ext(name)
	if ext == ".C" {
		return "cpp"
	}
	switch strings.ToLower(ext) {
	case ".c", ".h":
		return "c"
	case ".cc", ".cp", ".cpp", ".cxx", ".c++", ".hh", ".hpp", ".hxx", ".h++", ".ipp", ".tpp":
		return "cpp"
	case ".py", ".pyi":
		return "python"
	case ".java":
		return "java"
	case ".go":
		return "go"
	default:
		return ""
	}
}

type parsedFile struct {
	symbols    []symbolFact
	parseError bool
}

type symbolFact struct {
	ref, kind                     string
	startLine, endLine            int
	entry, deprecated, parseError bool
}

type definition struct {
	name, kind        string
	entry, deprecated bool
}

func parseSymbols(ctx context.Context, language string, source []byte) (parsedFile, error) {
	var result parsedFile
	err := parseSyntax(ctx, language, source, func(root *sitter.Node) {
		result.parseError = root.HasError()
		walkSymbols(ctx, language, root, source, func(_ *sitter.Node, fact symbolFact) {
			result.symbols = append(result.symbols, fact)
		})
	})
	return result, err
}

func parseSyntax(ctx context.Context, language string, source []byte, visit func(*sitter.Node)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var grammar *sitter.Language
	switch language {
	case "c":
		grammar = sitter.NewLanguage(c.Language())
	case "cpp":
		grammar = sitter.NewLanguage(cpp.Language())
	case "python":
		grammar = sitter.NewLanguage(python.Language())
	case "java":
		grammar = sitter.NewLanguage(java.Language())
	case "go":
		grammar = sitter.NewLanguage(golang.Language())
	default:
		return fmt.Errorf("analyzer: unsupported language %q", language)
	}
	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(grammar); err != nil {
		return fmt.Errorf("analyzer: set %s grammar: %w", language, err)
	}
	tree := parser.Parse(source, nil)
	if tree == nil {
		return errors.New("analyzer: Tree-sitter returned no tree")
	}
	defer tree.Close()
	visit(tree.RootNode())
	return ctx.Err()
}

func walkSymbols(ctx context.Context, language string, root *sitter.Node, source []byte, visit func(*sitter.Node, symbolFact)) {
	var classify func(*sitter.Node) definition
	switch language {
	case "python":
		classify = pythonDefinitions(root, source)
	case "java":
		classify = func(node *sitter.Node) definition { return javaDefinition(node, source) }
	case "go":
		classify = goDefinitions(root, source)
	default:
		classify = cDefinitions(root, source)
	}
	seen := make(map[string]bool)
	walk(root, func(node *sitter.Node) bool {
		if ctx.Err() != nil {
			return false
		}
		def := classify(node)
		if def.name == "" {
			return true
		}
		start, end := node.StartPosition(), node.EndPosition()
		endLine := end.Row + 1
		if end.Column == 0 && end.Row > start.Row {
			endLine--
		}
		ref := def.name
		if seen[ref] {
			ref = fmt.Sprintf("%s@%d:%d", ref, start.Row+1, start.Column+1)
		}
		seen[ref] = true
		visit(node, symbolFact{
			ref: ref, kind: def.kind,
			startLine: int(start.Row + 1), endLine: int(endLine), entry: def.entry,
			deprecated: def.deprecated, parseError: node.HasError(),
		})
		return true
	})
}

func walk(root *sitter.Node, visit func(*sitter.Node) bool) {
	if root == nil {
		return
	}
	cursor := root.Walk()
	defer cursor.Close()
	for {
		if node := cursor.Node(); node.IsNamed() && visit(node) && cursor.GotoFirstChild() {
			continue
		}
		for !cursor.GotoNextSibling() {
			if !cursor.GotoParent() {
				return
			}
		}
	}
}

func nodeText(node *sitter.Node, source []byte) string {
	if node == nil {
		return ""
	}
	return node.Utf8Text(source)
}

func declarationDeprecated(node *sitter.Node, source []byte) bool {
	previous := node.PrevNamedSibling()
	return previous != nil && previous.Kind() == "comment" && previous.EndPosition().Row+1 >= node.StartPosition().Row &&
		deprecatedTag.MatchString(nodeText(previous, source))
}

var deprecatedTag = regexp.MustCompile(`(?:^|\s|\*|#|/)@deprecated\b`)

func leadingComments(node *sitter.Node, source []byte) []string {
	var comments []string
	row := node.StartPosition().Row
	for comment := node.PrevNamedSibling(); comment != nil; comment = comment.PrevNamedSibling() {
		kind := comment.Kind()
		if kind != "comment" && kind != "line_comment" && kind != "block_comment" {
			break
		}
		start := comment.StartByte()
		lineStart := bytes.LastIndexByte(source[:start], '\n') + 1
		if comment.EndPosition().Row+1 < row || len(bytes.TrimSpace(source[lineStart:start])) != 0 {
			break
		}
		comments = append(comments, nodeText(comment, source))
		row = comment.StartPosition().Row
	}
	slices.Reverse(comments)
	return comments
}
