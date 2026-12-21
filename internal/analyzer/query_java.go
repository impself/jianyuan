package analyzer

import (
	"regexp"
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func javaDefinition(node *sitter.Node, source []byte) definition {
	kind := javaTypeKind(node.Kind())
	if kind == "" {
		switch node.Kind() {
		case "method_declaration", "constructor_declaration", "compact_constructor_declaration", "annotation_type_element_declaration":
			kind = "method"
		default:
			return definition{}
		}
	}
	name := nodeText(node.ChildByFieldName("name"), source)
	if name == "" {
		return definition{}
	}
	var owners []string
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		if javaTypeKind(parent.Kind()) != "" {
			if owner := nodeText(parent.ChildByFieldName("name"), source); owner != "" {
				owners = append(owners, owner)
			}
		}
		if parent.Kind() == "object_creation_expression" || parent.Kind() == "enum_constant" {
			return definition{}
		}
	}
	modifiers := node.NamedChild(0)
	public, static, deprecated := javaModifiers(modifiers, source)
	entry := len(owners) > 0 && node.Kind() == "method_declaration" && name == "main" && public && static && javaMainSignature(node, source)
	for _, text := range leadingComments(node, source) {
		deprecated = deprecated || (strings.HasPrefix(text, "/**") && javaDeprecatedTag.MatchString(text))
	}
	slices.Reverse(owners)
	return definition{strings.Join(append(owners, name), "."), kind, entry, deprecated}
}

func javaTypeKind(kind string) string {
	switch kind {
	case "class_declaration":
		return "class"
	case "interface_declaration", "annotation_type_declaration":
		return "interface"
	case "enum_declaration":
		return "enum"
	case "record_declaration":
		return "record"
	default:
		return ""
	}
}

func javaModifiers(modifiers *sitter.Node, source []byte) (public, static, deprecated bool) {
	if modifiers == nil || modifiers.Kind() != "modifiers" {
		return
	}
	for i := range modifiers.ChildCount() {
		child := modifiers.Child(i)
		switch child.Kind() {
		case "public":
			public = true
		case "static":
			static = true
		case "annotation", "marker_annotation":
			name := nodeText(child.ChildByFieldName("name"), source)
			deprecated = deprecated || name == "Deprecated" || name == "java.lang.Deprecated"
		}
	}
	return
}

func javaMainSignature(node *sitter.Node, source []byte) bool {
	if nodeText(node.ChildByFieldName("type"), source) != "void" || node.ChildByFieldName("body") == nil {
		return false
	}
	params := node.ChildByFieldName("parameters")
	if params == nil {
		return false
	}
	var param *sitter.Node
	for i := range params.NamedChildCount() {
		child := params.NamedChild(i)
		if child.Kind() == "line_comment" || child.Kind() == "block_comment" {
			continue
		}
		if param != nil {
			return false
		}
		param = child
	}
	if param == nil {
		return false
	}
	switch param.Kind() {
	case "formal_parameter":
		typ := param.ChildByFieldName("type")
		outer := javaDimensions(param.ChildByFieldName("dimensions"))
		if typ != nil && typ.Kind() == "array_type" {
			outer += javaDimensions(typ.ChildByFieldName("dimensions"))
			typ = typ.ChildByFieldName("element")
		}
		return outer == 1 && javaStringType(typ, source)
	case "spread_parameter":
		for i := range param.NamedChildCount() {
			if javaStringType(param.NamedChild(i), source) {
				return true
			}
		}
	}
	return false
}

func javaDimensions(node *sitter.Node) int {
	if node == nil {
		return 0
	}
	count := 0
	for i := range node.ChildCount() {
		if node.Child(i).Kind() == "[" {
			count++
		}
	}
	return count
}

func javaStringType(node *sitter.Node, source []byte) bool {
	if node == nil || (node.Kind() != "type_identifier" && node.Kind() != "scoped_type_identifier") {
		return false
	}
	name := strings.Join(strings.Fields(nodeText(node, source)), "")
	return name == "String" || name == "java.lang.String"
}

var javaDeprecatedTag = regexp.MustCompile(`(?m)^(?:/\*\*|[ \t]*\*)?[ \t]*@deprecated\b`)
