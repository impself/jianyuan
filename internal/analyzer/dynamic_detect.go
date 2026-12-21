package analyzer

import (
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func recordIndirect(node *sitter.Node, source []byte, language string, names map[string]bool) {
	if languageFamily(language) == "c" && node.Kind() == "function_declarator" {
		inner := node.ChildByFieldName("declarator")
		if inner != nil && inner.Kind() == "parenthesized_declarator" {
			pointer := inner.NamedChild(0)
			if pointer != nil && pointer.Kind() == "pointer_declarator" {
				names[declaratorName(pointer, source)] = true
			}
		}
	}
	if language == "go" && node.Kind() == "parameter_declaration" {
		if kind := node.ChildByFieldName("type"); kind != nil && kind.Kind() == "function_type" {
			for i := range node.ChildCount() {
				if node.FieldNameForChild(uint32(i)) == "name" {
					names[nodeText(node.Child(i), source)] = true
				}
			}
		}
	}
}

func indirectAssignment(node *sitter.Node, source []byte, local, global map[string]bool) bool {
	if node.Kind() != "assignment_expression" {
		return false
	}
	left := node.ChildByFieldName("left")
	if left != nil && left.Kind() == "subscript_expression" {
		left = left.ChildByFieldName("argument")
	}
	name := nodeText(left, source)
	return local[name] || global[name]
}

func reflectionCall(file *graphFile, call string) bool {
	target := importedName(file, call)
	switch file.language {
	case "python":
		return target == "getattr" || target == "builtins.getattr" || target == "__import__" ||
			strings.HasPrefix(target, "importlib.")
	case "java":
		switch lastPart(target) {
		case "getMethod", "getDeclaredMethod", "getConstructor", "getDeclaredConstructor", "invoke", "invokeExact", "newInstance":
			return true
		case "forName":
			return target == "Class.forName" || target == "java.lang.Class.forName"
		}
	case "go":
		return strings.HasPrefix(target, "reflect.")
	}
	return false
}
