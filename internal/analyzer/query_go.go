package analyzer

import (
	"go/ast"
	"go/doc/comment"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func goDefinitions(root *sitter.Node, source []byte) func(*sitter.Node) definition {
	mainPackage := false
	for i := range root.NamedChildCount() {
		if clause := root.NamedChild(i); clause.Kind() == "package_clause" {
			for j := range clause.NamedChildCount() {
				name := clause.NamedChild(j)
				if name.Kind() == "package_identifier" {
					mainPackage = nodeText(name, source) == "main"
					break
				}
			}
			break
		}
	}
	return func(node *sitter.Node) definition {
		var kind string
		declaration := node
		switch node.Kind() {
		case "function_declaration":
			kind = "function"
		case "method_declaration", "method_elem":
			kind = "method"
		case "type_spec", "type_alias":
			kind = "type"
			if dataType := node.ChildByFieldName("type"); dataType != nil {
				switch dataType.Kind() {
				case "struct_type":
					kind = "struct"
				case "interface_type":
					kind = "interface"
				}
			}
			// 单条 type 声明的文档属于外层声明；分组各成员有自己的文档。
			if parent := node.Parent(); parent != nil && parent.Kind() == "type_declaration" && parent.NamedChildCount() == 1 {
				declaration = parent
			}
		default:
			return definition{}
		}
		name := nodeText(node.ChildByFieldName("name"), source)
		if name == "" || name == "_" {
			return definition{}
		}
		if kind == "method" {
			owner := goMethodOwner(node, source)
			if owner == "" {
				return definition{}
			}
			name = owner + "." + name
		}
		entry := mainPackage && kind == "function" && name == "main" && goMainSignature(node)
		return definition{name, kind, entry, goDeprecated(leadingComments(declaration, source))}
	}
}

func goMainSignature(node *sitter.Node) bool {
	params := node.ChildByFieldName("parameters")
	if params == nil || node.ChildByFieldName("result") != nil || node.ChildByFieldName("type_parameters") != nil || node.ChildByFieldName("body") == nil {
		return false
	}
	for i := range params.NamedChildCount() {
		if params.NamedChild(i).Kind() != "comment" {
			return false
		}
	}
	return true
}

func goMethodOwner(node *sitter.Node, source []byte) string {
	if node.Kind() == "method_elem" {
		if iface := node.Parent(); iface != nil && iface.Kind() == "interface_type" {
			if decl := iface.Parent(); decl != nil && (decl.Kind() == "type_spec" || decl.Kind() == "type_alias") {
				return nodeText(decl.ChildByFieldName("name"), source)
			}
		}
		return ""
	}
	if receiver := node.ChildByFieldName("receiver"); receiver != nil {
		for i := range receiver.NamedChildCount() {
			parameter := receiver.NamedChild(i)
			if parameter.Kind() != "parameter_declaration" {
				continue
			}
			for typ := parameter.ChildByFieldName("type"); typ != nil; {
				switch typ.Kind() {
				case "type_identifier":
					return nodeText(typ, source)
				case "pointer_type", "parenthesized_type":
					typ = typ.NamedChild(0)
				case "generic_type":
					typ = typ.ChildByFieldName("type")
				default:
					return ""
				}
			}
			break
		}
	}
	return ""
}

func goDeprecated(comments []string) bool {
	if len(comments) == 0 {
		return false
	}
	group := ast.CommentGroup{List: make([]*ast.Comment, 0, len(comments))}
	for _, text := range comments {
		group.List = append(group.List, &ast.Comment{Text: text})
	}
	var parser comment.Parser
	for _, block := range parser.Parse(group.Text()).Content {
		if paragraph, ok := block.(*comment.Paragraph); ok && len(paragraph.Text) > 0 {
			if opening, ok := paragraph.Text[0].(comment.Plain); ok && strings.HasPrefix(string(opening), "Deprecated:") {
				return true
			}
		}
	}
	return false
}
