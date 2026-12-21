package analyzer

import (
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func cDefinitions(root *sitter.Node, source []byte) func(*sitter.Node) definition {
	callbacks := make(map[string]bool)
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() != "call_expression" {
			return true
		}
		var positions []uint
		switch nodeText(node.ChildByFieldName("function"), source) {
		case "mg_http_listen", "evhttp_set_cb", "uv_listen":
			positions = []uint{2}
		case "bufferevent_setcb":
			positions = []uint{1, 2, 3}
		}
		if args := node.ChildByFieldName("arguments"); args != nil {
			for _, position := range positions {
				if arg := args.NamedChild(position); arg != nil && (arg.Kind() == "identifier" || arg.Kind() == "qualified_identifier") {
					callbacks[nodeText(arg, source)] = true
				}
			}
		}
		return true
	})
	return func(node *sitter.Node) definition {
		def := cDefinition(node, source)
		if def.kind == "function" || def.kind == "method" {
			def.entry = def.entry || callbacks[def.name]
		}
		return def
	}
}

func cDefinition(node *sitter.Node, source []byte) definition {
	var name, kind string
	entry := false
	switch node.Kind() {
	case "function_definition":
		name = declaratorName(node.ChildByFieldName("declarator"), source)
		kind = "function"
		entry = receivesInput(node.ChildByFieldName("body"), source)
	case "class_specifier", "struct_specifier":
		if node.ChildByFieldName("body") == nil {
			return definition{}
		}
		name = nodeText(node.ChildByFieldName("name"), source)
		if parent := node.Parent(); name == "" && parent != nil && parent.Kind() == "type_definition" {
			name = declaratorName(parent.ChildByFieldName("declarator"), source)
		}
		kind = strings.TrimSuffix(node.Kind(), "_specifier")
	default:
		return definition{}
	}
	if name == "" {
		return definition{}
	}
	var scopes []string
	method := strings.Contains(strings.TrimPrefix(name, "::"), "::")
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		switch parent.Kind() {
		case "class_specifier", "struct_specifier", "namespace_definition":
			if field := nodeText(parent.ChildByFieldName("name"), source); field != "" {
				scopes = append(scopes, field)
				method = method || parent.Kind() != "namespace_definition"
			}
		}
	}
	if strings.HasPrefix(name, "::") {
		name = strings.TrimPrefix(name, "::")
	} else if len(scopes) > 0 {
		slices.Reverse(scopes)
		name = strings.Join(append(scopes, name), "::")
	}
	if kind == "function" && method {
		kind = "method"
	}
	export, deprecated := cAttributes(node, source)
	entry = entry || (name == "main" && kind == "function") || (export && (kind == "function" || kind == "method"))
	return definition{name, kind, entry, deprecated}
}

func declaratorName(node *sitter.Node, source []byte) string {
	for node != nil {
		switch node.Kind() {
		case "identifier", "field_identifier", "type_identifier", "qualified_identifier", "destructor_name", "operator_name", "template_function":
			return nodeText(node, source)
		case "operator_cast":
			return "operator " + nodeText(node.ChildByFieldName("type"), source)
		case "parenthesized_declarator", "reference_declarator":
			node = node.NamedChild(0)
		default:
			node = node.ChildByFieldName("declarator")
		}
	}
	return ""
}

func receivesInput(body *sitter.Node, source []byte) bool {
	if body == nil {
		return false
	}
	found := false
	walk(body, func(node *sitter.Node) bool {
		switch node.Kind() {
		case "function_definition", "lambda_expression", "class_specifier", "struct_specifier":
			return false
		case "call_expression":
			switch strings.TrimPrefix(nodeText(node.ChildByFieldName("function"), source), "::") {
			case "recv", "recvfrom", "recvmsg", "read", "fread", "fgets":
				found = true
			}
		}
		return !found
	})
	return found
}

func cAttributes(node *sitter.Node, source []byte) (export, deprecated bool) {
	deprecated = declarationDeprecated(node, source)
	if parent := node.Parent(); parent != nil && parent.Kind() == "template_declaration" {
		deprecated = deprecated || declarationDeprecated(parent, source)
	}
	walk(node, func(child *sitter.Node) bool {
		switch child.Kind() {
		case "compound_statement", "field_declaration_list", "parameter_list":
			return false
		case "attribute_specifier", "attribute_declaration", "ms_declspec_modifier":
			visibility, defaultValue := false, false
			walk(child, func(part *sitter.Node) bool {
				if part.Kind() == "identifier" || part.Kind() == "type_identifier" {
					switch nodeText(part, source) {
					case "deprecated":
						deprecated = true
					case "dllexport":
						export = true
					case "visibility":
						visibility = true
					}
				}
				defaultValue = defaultValue || (part.Kind() == "string_literal" && nodeText(part, source) == `"default"`)
				return true
			})
			export = export || (visibility && defaultValue)
			return false
		}
		return true
	})
	return
}
