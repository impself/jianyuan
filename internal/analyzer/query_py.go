package analyzer

import (
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func pythonDefinitions(root *sitter.Node, source []byte) func(*sitter.Node) definition {
	routers, commands, mainCalls := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range root.NamedChildCount() {
		node := root.NamedChild(i)
		if node.Kind() == "if_statement" && isMainGuard(node.ChildByFieldName("condition"), source) {
			walk(node.ChildByFieldName("consequence"), func(child *sitter.Node) bool {
				if child.Kind() == "call" {
					mainCalls[nodeText(child.ChildByFieldName("function"), source)] = true
				}
				return child.Kind() != "function_definition" && child.Kind() != "class_definition"
			})
		}
		if node.Kind() != "expression_statement" {
			continue
		}
		assignment := node.NamedChild(0)
		if assignment == nil || assignment.Kind() != "assignment" {
			continue
		}
		left, right := assignment.ChildByFieldName("left"), assignment.ChildByFieldName("right")
		if left == nil || left.Kind() != "identifier" || right == nil || right.Kind() != "call" {
			continue
		}
		factory := lastPart(nodeText(right.ChildByFieldName("function"), source))
		switch factory {
		case "Flask", "Blueprint", "FastAPI", "APIRouter":
			routers[nodeText(left, source)] = true
		case "Typer", "Group":
			commands[nodeText(left, source)] = true
		}
	}
	return func(node *sitter.Node) definition {
		var kind string
		switch node.Kind() {
		case "function_definition":
			kind = "function"
		case "class_definition":
			kind = "class"
		default:
			return definition{}
		}
		name := nodeText(node.ChildByFieldName("name"), source)
		if name == "" {
			return definition{}
		}
		var scope []string
		for parent := node.Parent(); parent != nil; parent = parent.Parent() {
			if parent.Kind() != "class_definition" && parent.Kind() != "function_definition" {
				continue
			}
			if len(scope) == 0 && kind == "function" && parent.Kind() == "class_definition" {
				kind = "method"
			}
			scope = append(scope, nodeText(parent.ChildByFieldName("name"), source))
		}
		entry := kind == "function" && len(scope) == 0 && mainCalls[name]
		declaration := node
		if parent := node.Parent(); parent != nil && parent.Kind() == "decorated_definition" {
			declaration = parent
		}
		deprecated := declarationDeprecated(declaration, source)
		if declaration.Kind() == "decorated_definition" {
			for i := range declaration.NamedChildCount() {
				child := declaration.NamedChild(i)
				if child.Kind() != "decorator" {
					continue
				}
				decorator := child.NamedChild(0)
				if decorator != nil && decorator.Kind() == "call" {
					decorator = decorator.ChildByFieldName("function")
				}
				name := nodeText(decorator, source)
				receiver, member, _ := strings.CutLast(name, ".")
				deprecated = deprecated || lastPart(name) == "deprecated"
				if kind == "class" {
					continue
				}
				switch lastPart(name) {
				case "route", "get", "post", "put", "patch", "delete", "options", "head", "websocket", "api_route":
					if routers[receiver] || isEnclosingFunctionParam(node, receiver, source) {
						kind, entry = "route", true
					}
				case "api_view", "action", "require_http_methods", "require_GET", "require_POST", "require_safe":
					kind, entry = "route", true
				case "command", "group":
					entry = entry || receiver == "click" || commands[receiver]
				case "method", "handler", "procedure":
					entry = entry || slices.Contains([]string{"rpc", "jsonrpc", "grpc"}, receiver)
				case "rpc", "rpc_handler":
					entry = true
				}
				entry = entry || (member == "consume" && receiver == "consumer")
			}
		}
		if body := node.ChildByFieldName("body"); body != nil {
			if first := body.NamedChild(0); first != nil && first.Kind() == "expression_statement" {
				if doc := first.NamedChild(0); doc != nil && doc.Kind() == "string" {
					deprecated = deprecated || deprecatedTag.MatchString(nodeText(doc, source))
				}
			}
			walk(body, func(child *sitter.Node) bool {
				switch child.Kind() {
				case "function_definition", "class_definition", "decorated_definition", "lambda":
					return false
				case "call":
					call := nodeText(child.ChildByFieldName("function"), source)
					if call == "warnings.warn" {
						deprecated = deprecated || warnsDeprecated(child.ChildByFieldName("arguments"), source)
					}
					entry = entry || (kind != "class" && (call == "input" || call == "argparse.ArgumentParser"))
				case "attribute":
					entry = entry || (kind != "class" && nodeText(child, source) == "sys.argv")
				}
				return true
			})
		}
		slices.Reverse(scope)
		return definition{strings.Join(append(scope, name), "."), kind, entry, deprecated}
	}
}

func isEnclosingFunctionParam(node *sitter.Node, name string, source []byte) bool {
	if name == "" {
		return false
	}
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		if parent.Kind() != "function_definition" {
			continue
		}
		params := parent.ChildByFieldName("parameters")
		if params == nil {
			continue
		}
		for i := range params.NamedChildCount() {
			p := params.NamedChild(i)
			switch p.Kind() {
			case "identifier":
				if nodeText(p, source) == name {
					return true
				}
			case "typed_parameter", "default_parameter", "typed_default_parameter":
				if id := p.ChildByFieldName("name"); id != nil && nodeText(id, source) == name {
					return true
				}
				if p.NamedChildCount() > 0 && nodeText(p.NamedChild(0), source) == name {
					return true
				}
			}
		}
	}
	return false
}

func lastPart(name string) string {
	if _, member, found := strings.CutLast(name, "."); found {
		return member
	}
	return name
}

func isMainGuard(condition *sitter.Node, source []byte) bool {
	if condition == nil || condition.Kind() != "comparison_operator" || condition.ChildCount() != 3 || condition.Child(1).Kind() != "==" {
		return false
	}
	left, right := nodeText(condition.NamedChild(0), source), nodeText(condition.NamedChild(1), source)
	return (left == "__name__" && strings.Trim(right, `"'`) == "__main__") ||
		(right == "__name__" && strings.Trim(left, `"'`) == "__main__")
}

func warnsDeprecated(args *sitter.Node, source []byte) bool {
	if args == nil {
		return false
	}
	for i := range args.NamedChildCount() {
		arg := args.NamedChild(i)
		if arg.Kind() == "keyword_argument" {
			if nodeText(arg.ChildByFieldName("name"), source) != "category" {
				continue
			}
			arg = arg.ChildByFieldName("value")
		}
		if arg != nil && arg.Kind() == "call" {
			arg = arg.ChildByFieldName("function")
		}
		if lastPart(nodeText(arg, source)) == "DeprecationWarning" {
			return true
		}
	}
	return false
}
