package analyzer

import (
	"context"
	"path"
	"strconv"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

func parseCalls(ctx context.Context, file analyzedFile, source []byte, modules map[string]string) ([]*callSymbol, error) {
	unit := &graphFile{path: file.Path, language: file.Language, imports: make(map[string]string)}
	if unit.language == "go" {
		unit.goImport = packageImport(path.Dir(unit.path), modules)
	}
	var symbols []*callSymbol
	err := parseSyntax(ctx, file.Language, source, func(root *sitter.Node) {
		globalIndirect := make(map[string]bool)
		walk(root, func(node *sitter.Node) bool {
			unit.recordImport(node, source)
			recordIndirect(node, source, unit.language, globalIndirect)
			return !nestedBody(node.Kind())
		})
		walkSymbols(ctx, unit.language, root, source, func(node *sitter.Node, fact symbolFact) {
			name, _, _ := strings.Cut(fact.ref, "@")
			symbol := &callSymbol{symbolFact: fact, file: unit, name: qualifiedName(name),
				fullRef: unit.path + "::" + fact.ref, unknown: file.ParseError || fact.parseError}
			switch fact.kind {
			case "function", "method", "route":
				body := node.ChildByFieldName("body")
				symbol.callable = body != nil
				if symbol.callable && !fact.parseError {
					symbol.collectCalls(ctx, node, body, source, globalIndirect)
				}
			}
			symbols = append(symbols, symbol)
		})
	})
	return symbols, err
}

func qualifiedName(name string) string {
	return strings.ReplaceAll(strings.TrimPrefix(name, "::"), "::", ".")
}

func nestedBody(kind string) bool {
	switch kind {
	case "function_definition", "class_definition", "class_specifier", "struct_specifier",
		"function_declaration", "method_declaration", "constructor_declaration",
		"compact_constructor_declaration", "func_literal", "lambda", "lambda_expression",
		"class_declaration", "interface_declaration", "enum_declaration", "record_declaration", "annotation_type_declaration":
		return true
	default:
		return false
	}
}

func (s *callSymbol) collectCalls(ctx context.Context, definition, body *sitter.Node, source []byte, globalIndirect map[string]bool) {
	localIndirect := make(map[string]bool)
	for i := range definition.NamedChildCount() {
		child := definition.NamedChild(i)
		if child.Kind() == "storage_class_specifier" && nodeText(child, source) == "static" {
			s.fileLocal = true
		}
		if child.Id() != body.Id() {
			walk(child, func(node *sitter.Node) bool {
				recordIndirect(node, source, s.file.language, localIndirect)
				return true
			})
		}
	}
	walk(body, func(node *sitter.Node) bool {
		if ctx.Err() != nil || nestedBody(node.Kind()) {
			return false
		}
		recordIndirect(node, source, s.file.language, localIndirect)
		return true
	})
	walk(body, func(node *sitter.Node) bool {
		if ctx.Err() != nil || nestedBody(node.Kind()) {
			return false
		}
		call, dynamic := callName(node, source, s.file.language)
		if dynamic || indirectAssignment(node, source, localIndirect, globalIndirect) ||
			(call != "" && (localIndirect[call] || globalIndirect[call] || reflectionCall(s.file, call))) {
			s.unknown = true
		} else if call != "" {
			s.calls = append(s.calls, call)
		}
		return true
	})
}

func callName(node *sitter.Node, source []byte, language string) (string, bool) {
	switch node.Kind() {
	case "method_invocation":
		member := nodeText(node.ChildByFieldName("name"), source)
		object := node.ChildByFieldName("object")
		if object == nil {
			return member, false
		}
		switch object.Kind() {
		case "identifier", "field_access", "this", "scoped_identifier":
			return nodeText(object, source) + "." + member, false
		default:
			return "", true
		}
	case "object_creation_expression":
		if language == "java" {
			name := nodeText(node.ChildByFieldName("type"), source)
			return name + "." + lastPart(name), false
		}
	case "call", "call_expression":
		target := node.ChildByFieldName("function")
		if target == nil {
			return "", true
		}
		switch target.Kind() {
		case "identifier", "qualified_identifier", "scoped_identifier", "attribute", "selector_expression":
			return qualifiedName(nodeText(target, source)), false
		case "template_function":
			return nodeText(target.ChildByFieldName("name"), source), false
		default:
			return "", true
		}
	}
	return "", false
}

func (f *graphFile) recordImport(node *sitter.Node, source []byte) {
	switch node.Kind() {
	case "preproc_include":
		name := strings.Trim(nodeText(node.ChildByFieldName("path"), source), "\"<>")
		if name != "" {
			f.includes = append(f.includes, name)
		}
	case "package_clause":
		f.pkg = nodeText(node.NamedChild(0), source)
	case "package_declaration":
		f.pkg = javaImportName(node, source)
	case "import_spec":
		file, err := strconv.Unquote(nodeText(node.ChildByFieldName("path"), source))
		if err == nil {
			if alias := nodeText(node.ChildByFieldName("name"), source); alias != "" {
				f.imports[alias] = file
			} else {
				f.implicitGoImports = append(f.implicitGoImports, file)
			}
		}
	case "import_declaration":
		if f.language == "java" {
			name := javaImportName(node, source)
			f.imports[lastPart(name)] = name
		}
	case "import_statement", "import_from_statement":
		module := pythonImportModule(f.path, nodeText(node.ChildByFieldName("module_name"), source))
		for i := range node.ChildCount() {
			if node.FieldNameForChild(uint32(i)) != "name" {
				continue
			}
			part := node.Child(i)
			if part.Kind() == "aliased_import" {
				name := nodeText(part.ChildByFieldName("name"), source)
				f.imports[nodeText(part.ChildByFieldName("alias"), source)] = joinQualified(module, name)
			} else {
				name := nodeText(part, source)
				alias := name
				if first, _, ok := strings.Cut(name, "."); module == "" && ok {
					alias, name = first, first
				}
				f.imports[alias] = joinQualified(module, name)
			}
		}
	}
}

func javaImportName(node *sitter.Node, source []byte) string {
	for i := range node.NamedChildCount() {
		child := node.NamedChild(i)
		if child.Kind() == "identifier" || child.Kind() == "scoped_identifier" {
			return nodeText(child, source)
		}
	}
	return ""
}

func pythonImportModule(file, module string) string {
	if !strings.HasPrefix(module, ".") {
		return module
	}
	dir := path.Dir(file)
	module = strings.TrimPrefix(module, ".")
	for strings.HasPrefix(module, ".") {
		module = strings.TrimPrefix(module, ".")
		dir = path.Dir(dir)
	}
	pkg := strings.ReplaceAll(strings.TrimPrefix(dir, "."), "/", ".")
	return joinQualified(pkg, module)
}

func joinQualified(owner, name string) string {
	if owner == "" || name == "" {
		return owner + name
	}
	return owner + "." + name
}
