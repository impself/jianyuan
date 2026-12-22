package analyzer

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

var pyInputMarkers = []string{
	"request.args", "request.form", "request.json", "request.data",
	"request.values", "request.GET", "request.POST", "request.cookies",
	"sys.argv", "input(", "os.environ.get(", "os.getenv(",
}

var pySanitizerCalls = map[string]bool{
	"shlex.quote": true, "os.path.basename": true, "html.escape": true, "int": true, "float": true,
}

var pyIdentRE = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)

// analyzePythonTaint 在 Python 单函数 AST 上执行轻量前向过程内污点分析，识别白名单/转义净化与参数化 SQL。
func analyzePythonTaint(root *sitter.Node, source []byte, filePath string, reachable map[string]bool) []TaintPath {
	var paths []TaintPath
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() != "function_definition" {
			return true
		}
		name := nodeText(node.ChildByFieldName("name"), source)
		if name == "" {
			return true
		}
		funcRef := filePath + "::" + name
		body := node.ChildByFieldName("body")
		if body == nil {
			return false
		}
		env := seedPyParams(node, funcRef, source, reachable)
		walkPyBlock(body, funcRef, source, env, &paths)
		return false
	})
	return paths
}

func seedPyParams(fn *sitter.Node, funcRef string, source []byte, reachable map[string]bool) map[string]taintInfo {
	env := map[string]taintInfo{}
	if !reachable[funcRef] {
		return env
	}
	params := fn.ChildByFieldName("parameters")
	if params == nil {
		return env
	}
	for i := range params.NamedChildCount() {
		p := params.NamedChild(i)
		var pName string
		switch p.Kind() {
		case "identifier":
			pName = nodeText(p, source)
		case "typed_parameter", "default_parameter", "typed_default_parameter":
			pName = firstPyParamIdent(p, source)
		}
		if pName == "" || pName == "self" || pName == "cls" {
			continue
		}
		env[pName] = taintInfo{
			sourceLine: int(p.StartPosition().Row + 1),
			sourceExpr: "param:" + pName,
			hops:       []string{pName},
		}
	}
	return env
}

func firstPyParamIdent(node *sitter.Node, source []byte) string {
	if name := node.ChildByFieldName("name"); name != nil {
		return nodeText(name, source)
	}
	if node.NamedChildCount() > 0 && node.NamedChild(0).Kind() == "identifier" {
		return nodeText(node.NamedChild(0), source)
	}
	return ""
}

func walkPyBlock(block *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if block == nil {
		return
	}
	for i := range block.NamedChildCount() {
		stmt := block.NamedChild(i)
		switch stmt.Kind() {
		case "function_definition":
			nestedName := nodeText(stmt.ChildByFieldName("name"), source)
			nestedRef := funcRef + "." + nestedName
			nestedEnv := maps.Clone(env)
			walkPyBlock(stmt.ChildByFieldName("body"), nestedRef, source, nestedEnv, paths)
		case "expression_statement":
			if stmt.NamedChildCount() > 0 {
				handlePyExprStmt(stmt.NamedChild(0), funcRef, source, env, paths)
			}
		case "if_statement":
			handlePyIf(stmt, funcRef, source, env, paths)
		case "for_statement", "while_statement", "with_statement", "try_statement":
			walkPyBlock(stmt.ChildByFieldName("body"), funcRef, source, env, paths)
		case "return_statement":
			walkPyCalls(stmt, funcRef, source, env, paths)
		}
	}
}

func handlePyExprStmt(expr *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if expr == nil {
		return
	}
	if expr.Kind() == "assignment" {
		lhs := strings.TrimSpace(nodeText(expr.ChildByFieldName("left"), source))
		rhs := expr.ChildByFieldName("right")
		walkPyCalls(rhs, funcRef, source, env, paths)
		if lhs == "" || strings.ContainsAny(lhs, ".,[") {
			return
		}
		if info, ok := matchPyExprTaint(rhs, source, env); ok {
			env[lhs] = extendTaint(info, lhs)
		} else {
			delete(env, lhs)
		}
		return
	}
	walkPyCalls(expr, funcRef, source, env, paths)
}

func walkPyCalls(node *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if node == nil {
		return
	}
	walk(node, func(child *sitter.Node) bool {
		if child.Kind() != "call" {
			return true
		}
		hit, ok := classifyPythonSink(child, funcRef, source)
		if !ok {
			return true
		}
		args := child.ChildByFieldName("arguments")
		if args == nil {
			return true
		}
		var target *sitter.Node
		if hit.Kind == "sql_concat" {
			target = args.NamedChild(0)
		} else {
			target = args
		}
		if info, tainted := matchPyExprTaint(target, source, env); tainted {
			*paths = append(*paths, TaintPath{
				FuncSymbol: funcRef,
				SourceLine: info.sourceLine,
				SourceExpr: info.sourceExpr,
				SinkLine:   hit.Line,
				SinkKind:   hit.Kind,
				TraceHops:  append(slices.Clone(info.hops), hit.Callee),
				Sanitized:  info.sanitized,
			})
		}
		return true
	})
}

func handlePyIf(ifNode *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	cond := ifNode.ChildByFieldName("condition")
	cons := ifNode.ChildByFieldName("consequence")
	alt := ifNode.ChildByFieldName("alternative")
	checked := extractPyValidatedVars(cond, source)
	if len(checked) > 0 && pyBlockTerminates(cons, source) {
		markSanitized(env, checked)
		if alt != nil {
			walkPyBlock(alt, funcRef, source, env, paths)
		}
		return
	}
	consEnv := maps.Clone(env)
	if len(checked) > 0 {
		markSanitized(consEnv, checked)
	}
	walkPyBlock(cons, funcRef, source, consEnv, paths)
	if alt != nil {
		walkPyBlock(alt, funcRef, source, maps.Clone(env), paths)
	}
}

func extractPyValidatedVars(cond *sitter.Node, source []byte) []string {
	if cond == nil {
		return nil
	}
	text := nodeText(cond, source)
	isGuard := strings.Contains(text, " not in ") || strings.Contains(text, " in ") ||
		strings.Contains(text, "isdigit(") || strings.Contains(text, "isalnum(") ||
		strings.Contains(text, "match(") || strings.Contains(text, "fullmatch(") ||
		strings.Contains(text, "ALLOW") || strings.Contains(text, "valid")
	if !isGuard {
		return nil
	}
	var vars []string
	seen := map[string]bool{}
	for _, tok := range pyIdentRE.FindAllString(text, -1) {
		if tok == "not" || tok == "in" || tok == "if" || tok == "and" || tok == "or" || seen[tok] {
			continue
		}
		seen[tok] = true
		vars = append(vars, tok)
	}
	return vars
}

func pyBlockTerminates(block *sitter.Node, source []byte) bool {
	if block == nil {
		return false
	}
	text := nodeText(block, source)
	return strings.Contains(text, "return") || strings.Contains(text, "raise")
}

func matchPyExprTaint(node *sitter.Node, source []byte, env map[string]taintInfo) (taintInfo, bool) {
	if node == nil {
		return taintInfo{}, false
	}
	text := nodeText(node, source)
	// 检查是否直接经过净化函数包装（如 shlex.quote(cmd) / os.path.basename(p) / int(x)）。
	sanitizedByCall := false
	if node.Kind() == "call" {
		callee := strings.TrimSpace(nodeText(node.ChildByFieldName("function"), source))
		if pySanitizerCalls[callee] {
			sanitizedByCall = true
		}
	}
	for _, marker := range pyInputMarkers {
		if strings.Contains(text, marker) {
			return taintInfo{
				sourceLine: int(node.StartPosition().Row + 1),
				sourceExpr: strings.TrimRight(marker, "("),
				hops:       []string{strings.TrimRight(marker, "(")},
				sanitized:  sanitizedByCall,
			}, true
		}
	}
	var fallback *taintInfo
	for _, tok := range pyIdentRE.FindAllString(text, -1) {
		info, ok := env[tok]
		if !ok {
			continue
		}
		if sanitizedByCall {
			info.sanitized = true
			return info, true
		}
		if !info.sanitized {
			return info, true
		}
		copied := info
		fallback = &copied
	}
	if fallback != nil {
		return *fallback, true
	}
	return taintInfo{}, false
}
