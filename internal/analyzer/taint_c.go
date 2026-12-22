package analyzer

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

type taintInfo struct {
	sourceLine int
	sourceExpr string
	hops       []string
	sanitized  bool
}

var cInputAPIs = map[string]bool{
	"recv": true, "recvfrom": true, "read": true, "fread": true,
	"fgets": true, "gets": true, "getenv": true, "scanf": true, "sscanf": true,
}

var cIdentRE = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)

// analyzeCTaint 在 C/C++ 单函数 AST 上执行轻量前向过程内污点分析，并识别边界校验净化。
func analyzeCTaint(root *sitter.Node, source []byte, filePath string, reachable map[string]bool) []TaintPath {
	var paths []TaintPath
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() != "function_definition" {
			return true
		}
		name := declaratorName(node.ChildByFieldName("declarator"), source)
		if name == "" {
			return true
		}
		funcRef := filePath + "::" + name
		body := node.ChildByFieldName("body")
		if body == nil {
			return false
		}
		env := seedCParams(node, name, funcRef, source, reachable)
		walkCBlock(body, funcRef, source, env, &paths)
		return false
	})
	return paths
}

func seedCParams(fn *sitter.Node, name, funcRef string, source []byte, reachable map[string]bool) map[string]taintInfo {
	env := map[string]taintInfo{}
	if name != "main" && !reachable[funcRef] {
		return env
	}
	params := findCParamList(fn.ChildByFieldName("declarator"))
	if params == nil {
		return env
	}
	for i := range params.NamedChildCount() {
		p := params.NamedChild(i)
		if p.Kind() != "parameter_declaration" {
			continue
		}
		pName := declaratorName(p.ChildByFieldName("declarator"), source)
		if pName == "" || pName == "argc" {
			continue
		}
		line := int(p.StartPosition().Row + 1)
		env[pName] = taintInfo{
			sourceLine: line,
			sourceExpr: "param:" + pName,
			hops:       []string{pName},
		}
	}
	return env
}

func findCParamList(decl *sitter.Node) *sitter.Node {
	for decl != nil {
		if decl.Kind() == "function_declarator" {
			return decl.ChildByFieldName("parameters")
		}
		decl = decl.ChildByFieldName("declarator")
	}
	return nil
}

func walkCBlock(block *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if block == nil {
		return
	}
	for i := range block.NamedChildCount() {
		stmt := block.NamedChild(i)
		switch stmt.Kind() {
		case "compound_statement":
			walkCBlock(stmt, funcRef, source, env, paths)
		case "declaration":
			handleCDeclaration(stmt, funcRef, source, env, paths)
		case "expression_statement":
			if stmt.NamedChildCount() > 0 {
				handleCExpr(stmt.NamedChild(0), funcRef, source, env, paths)
			}
		case "if_statement":
			handleCIf(stmt, funcRef, source, env, paths)
		case "for_statement", "while_statement", "do_statement":
			walkCBlock(stmt.ChildByFieldName("body"), funcRef, source, env, paths)
		case "return_statement":
			if stmt.NamedChildCount() > 0 {
				handleCExpr(stmt.NamedChild(0), funcRef, source, env, paths)
			}
		}
	}
}

func handleCDeclaration(decl *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	for i := range decl.NamedChildCount() {
		child := decl.NamedChild(i)
		if child.Kind() != "init_declarator" {
			continue
		}
		lhs := declaratorName(child.ChildByFieldName("declarator"), source)
		rhs := child.ChildByFieldName("value")
		if rhs == nil {
			continue
		}
		handleCExpr(rhs, funcRef, source, env, paths)
		if lhs == "" {
			continue
		}
		if info, ok := matchCExprTaint(rhs, source, env); ok {
			env[lhs] = extendTaint(info, lhs)
		} else {
			delete(env, lhs)
		}
	}
}

func handleCExpr(expr *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if expr == nil {
		return
	}
	switch expr.Kind() {
	case "assignment_expression":
		lhsNode := expr.ChildByFieldName("left")
		rhsNode := expr.ChildByFieldName("right")
		handleCExpr(rhsNode, funcRef, source, env, paths)
		lhs := baseCIdent(lhsNode, source)
		if lhs == "" {
			return
		}
		if info, ok := matchCExprTaint(rhsNode, source, env); ok {
			env[lhs] = extendTaint(info, lhs)
		} else {
			delete(env, lhs)
		}
	case "call_expression":
		handleCCall(expr, funcRef, source, env, paths)
	default:
		walk(expr, func(child *sitter.Node) bool {
			if child != expr && child.Kind() == "call_expression" {
				handleCCall(child, funcRef, source, env, paths)
				return false
			}
			return true
		})
	}
}

func handleCCall(call *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	callee := shortCCallee(nodeText(call.ChildByFieldName("function"), source))
	args := call.ChildByFieldName("arguments")
	line := int(call.StartPosition().Row + 1)

	// 输入 API 会同时污染缓冲区实参（如 recv(fd, buf, ...)、fgets(buf, ...)、read(fd, buf, ...)）。
	if cInputAPIs[callee] && args != nil {
		var bufIdx int = -1
		switch callee {
		case "recv", "recvfrom", "read":
			bufIdx = 1
		case "fgets", "gets", "fread":
			bufIdx = 0
		}
		if bufIdx >= 0 && uint(bufIdx) < args.NamedChildCount() {
			if bufName := baseCIdent(args.NamedChild(uint(bufIdx)), source); bufName != "" {
				env[bufName] = taintInfo{sourceLine: line, sourceExpr: callee + "(...)", hops: []string{bufName}}
			}
		}
	}

	// 检查危险 Sink 参数位是否带污点。
	if kind, ok := cSinkKinds[callee]; ok && args != nil && kind != "memory_free" {
		if info, tainted := matchCSinkArgTaint(callee, kind, args, source, env); tainted {
			*paths = append(*paths, TaintPath{
				FuncSymbol: funcRef,
				SourceLine: info.sourceLine,
				SourceExpr: info.sourceExpr,
				SinkLine:   line,
				SinkKind:   kind,
				TraceHops:  append(slices.Clone(info.hops), callee),
				Sanitized:  info.sanitized,
			})
		}
	}

	// 字符串/内存拷贝向目标缓冲区传播污点。
	if args != nil && args.NamedChildCount() >= 2 {
		switch callee {
		case "strcpy", "strncpy", "strcat", "strncat", "memcpy", "memmove":
			dst := baseCIdent(args.NamedChild(0), source)
			if info, ok := matchCExprTaint(args.NamedChild(1), source, env); ok && dst != "" {
				env[dst] = extendTaint(info, dst)
			}
		case "sprintf", "snprintf":
			dst := baseCIdent(args.NamedChild(0), source)
			start := uint(2)
			if callee == "snprintf" {
				start = 3
			}
			for idx := start; idx < args.NamedChildCount(); idx++ {
				if info, ok := matchCExprTaint(args.NamedChild(idx), source, env); ok && dst != "" {
					env[dst] = extendTaint(info, dst)
					break
				}
			}
		}
	}
}

func matchCSinkArgTaint(callee, kind string, args *sitter.Node, source []byte, env map[string]taintInfo) (taintInfo, bool) {
	if kind == "format_string" {
		fmtIdx := uint(0)
		if callee == "fprintf" || callee == "syslog" {
			fmtIdx = 1
		}
		arg := args.NamedChild(fmtIdx)
		if arg == nil || isCStringLiteral(arg) {
			return taintInfo{}, false
		}
		return matchCExprTaint(arg, source, env)
	}
	if callee == "memcpy" || callee == "memmove" {
		// 对 memcpy(dst, src, len)，若 len 被明确边界校验则认为已净化；若 src 或 len 任一未净化则命中。
		srcInfo, srcHit := matchCExprTaint(args.NamedChild(1), source, env)
		lenInfo, lenHit := matchCExprTaint(args.NamedChild(2), source, env)
		switch {
		case lenHit && !lenInfo.sanitized:
			return lenInfo, true
		case srcHit && !srcInfo.sanitized:
			if lenHit && lenInfo.sanitized {
				srcInfo.sanitized = true
			}
			return srcInfo, true
		case lenHit:
			return lenInfo, true
		case srcHit:
			return srcInfo, true
		default:
			return taintInfo{}, false
		}
	}
	startIdx := uint(0)
	if kind == "buffer_copy" && callee != "gets" {
		startIdx = 1
	}
	for i := startIdx; i < args.NamedChildCount(); i++ {
		if info, ok := matchCExprTaint(args.NamedChild(i), source, env); ok {
			return info, true
		}
	}
	return taintInfo{}, false
}

func handleCIf(ifNode *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	cond := ifNode.ChildByFieldName("condition")
	cons := ifNode.ChildByFieldName("consequence")
	alt := ifNode.ChildByFieldName("alternative")
	checked := extractCBoundsCheckedVars(cond, source)

	// 守卫式 return（如 if (n >= sizeof(buf)) return -1;）使后续同函数体内的对应变量标为 sanitized。
	if len(checked) > 0 && blockTerminates(cons, source) {
		markSanitized(env, checked)
		if alt != nil {
			walkCBlock(alt, funcRef, source, env, paths)
		}
		return
	}

	// 包裹式守卫（如 if (n < sizeof(buf)) { memcpy(..., n); }）仅在 consequence 分支内将变量标为 sanitized。
	consEnv := maps.Clone(env)
	if len(checked) > 0 {
		markSanitized(consEnv, checked)
	}
	walkCBranch(cons, funcRef, source, consEnv, paths)
	if alt != nil {
		walkCBranch(alt, funcRef, source, maps.Clone(env), paths)
	}
}

func walkCBranch(node *sitter.Node, funcRef string, source []byte, env map[string]taintInfo, paths *[]TaintPath) {
	if node == nil {
		return
	}
	switch node.Kind() {
	case "compound_statement":
		walkCBlock(node, funcRef, source, env, paths)
	case "else_clause":
		if node.NamedChildCount() > 0 {
			walkCBranch(node.NamedChild(0), funcRef, source, env, paths)
		}
	case "if_statement":
		handleCIf(node, funcRef, source, env, paths)
	case "expression_statement":
		if node.NamedChildCount() > 0 {
			handleCExpr(node.NamedChild(0), funcRef, source, env, paths)
		}
	}
}

func extractCBoundsCheckedVars(cond *sitter.Node, source []byte) []string {
	if cond == nil {
		return nil
	}
	text := nodeText(cond, source)
	hasBoundsOp := strings.ContainsAny(text, "<>") || strings.Contains(text, "sizeof") || strings.Contains(text, "MAX_") || strings.Contains(text, "LIMIT") || strings.Contains(text, "validate") || strings.Contains(text, "is_safe")
	if !hasBoundsOp {
		return nil
	}
	var vars []string
	seen := map[string]bool{}
	for _, tok := range cIdentRE.FindAllString(text, -1) {
		if tok == "sizeof" || tok == "if" || tok == "NULL" || seen[tok] {
			continue
		}
		seen[tok] = true
		vars = append(vars, tok)
	}
	return vars
}

func blockTerminates(node *sitter.Node, source []byte) bool {
	if node == nil {
		return false
	}
	text := nodeText(node, source)
	return strings.Contains(text, "return") || strings.Contains(text, "exit(") || strings.Contains(text, "abort(")
}

func markSanitized(env map[string]taintInfo, vars []string) {
	for _, name := range vars {
		if info, ok := env[name]; ok {
			info.sanitized = true
			env[name] = info
		}
	}
}

func matchCExprTaint(node *sitter.Node, source []byte, env map[string]taintInfo) (taintInfo, bool) {
	if node == nil {
		return taintInfo{}, false
	}
	if node.Kind() == "call_expression" {
		callee := shortCCallee(nodeText(node.ChildByFieldName("function"), source))
		if cInputAPIs[callee] {
			return taintInfo{
				sourceLine: int(node.StartPosition().Row + 1),
				sourceExpr: callee + "(...)",
				hops:       []string{callee},
			}, true
		}
	}
	text := nodeText(node, source)
	var fallback *taintInfo
	for _, tok := range cIdentRE.FindAllString(text, -1) {
		info, ok := env[tok]
		if !ok {
			continue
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

func baseCIdent(node *sitter.Node, source []byte) string {
	for node != nil {
		switch node.Kind() {
		case "identifier":
			return nodeText(node, source)
		case "pointer_expression", "parenthesized_expression", "subscript_expression", "field_expression":
			if arg := node.ChildByFieldName("argument"); arg != nil {
				node = arg
				continue
			}
			node = node.NamedChild(0)
		default:
			return ""
		}
	}
	return ""
}

func extendTaint(info taintInfo, hop string) taintInfo {
	if len(info.hops) > 0 && info.hops[len(info.hops)-1] == hop {
		return info
	}
	next := info
	next.hops = append(slices.Clone(info.hops), hop)
	return next
}
