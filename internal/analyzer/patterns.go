package analyzer

import (
	"regexp"
	"slices"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"

	"yuanjian/internal/sandbox"
)

// SymbolLoc 记录入口符号及其所在行号，供阶段 1 切片与 Hunter 简报使用。
type SymbolLoc struct {
	SymbolRef string `json:"symbol_ref"`
	Kind      string `json:"kind"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// SinkHit 记录 AST 识别到的危险调用点。
type SinkHit struct {
	FuncSymbol string `json:"func_symbol"`
	Line       int    `json:"line"`
	Callee     string `json:"callee"`
	Kind       string `json:"kind"` // buffer_copy | cmd_exec | sql_concat | deserialization | path_traversal | format_string | memory_free | template_inj | ssrf
}

// TaintPath 记录单函数过程内污点从源到危险 Sink 的传播路径。
type TaintPath struct {
	FuncSymbol string   `json:"func_symbol"`
	SourceLine int      `json:"source_line"`
	SourceExpr string   `json:"source_expr"`
	SinkLine   int      `json:"sink_line"`
	SinkKind   string   `json:"sink_kind"`
	TraceHops  []string `json:"trace_hops"`
	Sanitized  bool     `json:"sanitized"`
}

// FileProfile 是阶段 0 为单个授权源码文件生成的零 LLM 确定性画像。
type FileProfile struct {
	Path              string                 `json:"path"`
	FileHash          string                 `json:"file_hash"`
	Language          string                 `json:"language"`
	Lines             int                    `json:"lines"`
	Entrypoints       []SymbolLoc            `json:"entrypoints"`
	MinEntryDistance  int                    `json:"min_entry_distance"`
	AttackerReachable bool                   `json:"attacker_reachable"`
	DangerousSinks    []SinkHit              `json:"dangerous_sinks"`
	TaintPaths        []TaintPath            `json:"taint_paths"`
	SemgrepHits       []sandbox.StaticSignal `json:"semgrep_hits"`
	RegexHits         []sandbox.StaticSignal `json:"regex_hits"`
}

var cSinkKinds = map[string]string{
	"strcpy": "buffer_copy", "strcat": "buffer_copy", "strncpy": "buffer_copy", "strncat": "buffer_copy",
	"sprintf": "buffer_copy", "vsprintf": "buffer_copy", "gets": "buffer_copy",
	"memcpy": "buffer_copy", "memmove": "buffer_copy", "realloc": "buffer_copy",
	"scanf": "buffer_copy", "sscanf": "buffer_copy",
	"system": "cmd_exec", "popen": "cmd_exec", "_system": "cmd_exec", "_popen": "cmd_exec",
	"execl": "cmd_exec", "execlp": "cmd_exec", "execle": "cmd_exec",
	"execv": "cmd_exec", "execvp": "cmd_exec", "execve": "cmd_exec",
	"_execl": "cmd_exec", "_execlp": "cmd_exec", "_execle": "cmd_exec",
	"_execv": "cmd_exec", "_execvp": "cmd_exec", "_execve": "cmd_exec",
	"printf": "format_string", "fprintf": "format_string", "syslog": "format_string",
	"free": "memory_free",
}

var pyCmdSinks = map[string]bool{
	"eval": true, "exec": true, "os.system": true, "os.popen": true,
}

var pySubprocessSinks = map[string]bool{
	"subprocess.run": true, "subprocess.Popen": true, "subprocess.call": true,
	"subprocess.check_output": true, "subprocess.check_call": true,
}

var pySSRFSinks = map[string]bool{
	"requests.get": true, "requests.post": true, "requests.put": true,
	"requests.delete": true, "requests.request": true, "urllib.request.urlopen": true,
}

type regexRule struct {
	id, severity, message string
	pattern               *regexp.Regexp
}

var staticRegexRules = []regexRule{
	{
		id:       "hardcoded_secret",
		severity: "HIGH",
		message:  "检测到疑似硬编码密钥或访问令牌",
		pattern:  regexp.MustCompile(`(?i)(?:api[_-]?key|secret[_-]?key|access[_-]?token|password)\s*[:=]\s*["'][A-Za-z0-9_\-./+=]{12,}["']`),
	},
	{
		id:       "disabled_tls_verify",
		severity: "HIGH",
		message:  "检测到禁用 TLS 证书校验",
		pattern:  regexp.MustCompile(`(?:verify\s*=\s*False|CURLOPT_SSL_VERIFYPEER\s*,\s*0|InsecureSkipVerify\s*:\s*true)`),
	},
	{
		id:       "weak_crypto",
		severity: "MEDIUM",
		message:  "检测到弱哈希或 ECB 分组模式",
		pattern:  regexp.MustCompile(`(?i)\b(?:hashlib\.(?:md5|sha1)|AES\.MODE_ECB|EVP_md5|EVP_sha1|MD5_Init|SHA1_Init)\b`),
	},
}

// scanSinksAndSignals 一次遍历提取 AST 危险 Sink 与跨语言正则安全线索。
func scanSinksAndSignals(filePath, language string, root *sitter.Node, source []byte) ([]SinkHit, []sandbox.StaticSignal) {
	var sinks []SinkHit
	switch language {
	case "c", "cpp":
		sinks = scanCSinks(filePath, root, source)
	case "python":
		sinks = scanPythonSinks(filePath, root, source)
	}
	signals := scanRegexSignals(filePath, source)
	return sinks, signals
}

func collectCMacroAliases(root *sitter.Node, source []byte) map[string]string {
	aliases := map[string]string{}
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() != "preproc_def" {
			return true
		}
		name := strings.TrimSpace(nodeText(node.ChildByFieldName("name"), source))
		val := strings.TrimSpace(nodeText(node.ChildByFieldName("value"), source))
		if name != "" && val != "" && !strings.ContainsAny(val, " \t()") {
			aliases[name] = val
		}
		return false
	})
	return aliases
}

func resolveCMacroAlias(callee string, aliases map[string]string) string {
	cur := callee
	for range 4 {
		next, ok := aliases[cur]
		if !ok || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func scanCSinks(filePath string, root *sitter.Node, source []byte) []SinkHit {
	aliases := collectCMacroAliases(root, source)
	var hits []SinkHit
	funcStack := []string{}
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() == "function_definition" {
			name := declaratorName(node.ChildByFieldName("declarator"), source)
			ref := filePath + "::" + name
			funcStack = append(funcStack, ref)
			walkCSinkBody(node.ChildByFieldName("body"), ref, source, aliases, &hits)
			funcStack = funcStack[:len(funcStack)-1]
			return false
		}
		if len(funcStack) == 0 && node.Kind() == "call_expression" {
			if hit, ok := classifyCSink(node, filePath, source, aliases); ok {
				hits = append(hits, hit)
			}
		}
		return true
	})
	return hits
}

func walkCSinkBody(body *sitter.Node, funcRef string, source []byte, aliases map[string]string, hits *[]SinkHit) {
	if body == nil {
		return
	}
	walk(body, func(node *sitter.Node) bool {
		if node.Kind() == "delete_expression" {
			*hits = append(*hits, SinkHit{
				FuncSymbol: funcRef,
				Line:       int(node.StartPosition().Row + 1),
				Callee:     "delete",
				Kind:       "memory_free",
			})
			return true
		}
		if node.Kind() == "call_expression" {
			if hit, ok := classifyCSink(node, funcRef, source, aliases); ok {
				*hits = append(*hits, hit)
			}
		}
		return true
	})
}

func classifyCSink(call *sitter.Node, funcRef string, source []byte, aliases map[string]string) (SinkHit, bool) {
	fnNode := call.ChildByFieldName("function")
	raw := nodeText(fnNode, source)
	callee := shortCCallee(resolveCMacroAlias(shortCCallee(raw), aliases))
	kind, ok := cSinkKinds[callee]
	if !ok {
		return SinkHit{}, false
	}
	if kind == "format_string" {
		args := call.ChildByFieldName("arguments")
		var fmtIdx uint
		if callee == "fprintf" || callee == "syslog" {
			fmtIdx = 1
		}
		if args == nil {
			return SinkHit{}, false
		}
		arg := args.NamedChild(fmtIdx)
		if arg == nil || isCStringLiteral(arg) {
			return SinkHit{}, false
		}
	}
	return SinkHit{
		FuncSymbol: funcRef,
		Line:       int(call.StartPosition().Row + 1),
		Callee:     callee,
		Kind:       kind,
	}, true
}

func shortCCallee(raw string) string {
	raw = strings.TrimSpace(raw)
	if idx := strings.LastIndex(raw, "::"); idx >= 0 {
		raw = raw[idx+2:]
	}
	if idx := strings.LastIndexAny(raw, ".>"); idx >= 0 {
		raw = raw[idx+1:]
	}
	return strings.TrimSpace(raw)
}

func isCStringLiteral(node *sitter.Node) bool {
	if node == nil {
		return false
	}
	switch node.Kind() {
	case "string_literal", "concatenated_string":
		return true
	case "parenthesized_expression":
		return node.NamedChildCount() == 1 && isCStringLiteral(node.NamedChild(0))
	default:
		return false
	}
}

func scanPythonSinks(filePath string, root *sitter.Node, source []byte) []SinkHit {
	var hits []SinkHit
	walk(root, func(node *sitter.Node) bool {
		if node.Kind() == "function_definition" {
			name := nodeText(node.ChildByFieldName("name"), source)
			ref := filePath + "::" + name
			walkPySinkBody(node.ChildByFieldName("body"), ref, source, &hits)
			return false
		}
		if node.Kind() == "call" {
			if hit, ok := classifyPythonSink(node, filePath, source); ok {
				hits = append(hits, hit)
			}
		}
		return true
	})
	return hits
}

func walkPySinkBody(body *sitter.Node, funcRef string, source []byte, hits *[]SinkHit) {
	if body == nil {
		return
	}
	walk(body, func(node *sitter.Node) bool {
		if node.Kind() == "function_definition" {
			name := nodeText(node.ChildByFieldName("name"), source)
			nestedRef := funcRef + "." + name
			walkPySinkBody(node.ChildByFieldName("body"), nestedRef, source, hits)
			return false
		}
		if node.Kind() == "call" {
			if hit, ok := classifyPythonSink(node, funcRef, source); ok {
				*hits = append(*hits, hit)
			}
		}
		return true
	})
}

func classifyPythonSink(call *sitter.Node, funcRef string, source []byte) (SinkHit, bool) {
	callee := strings.TrimSpace(nodeText(call.ChildByFieldName("function"), source))
	args := call.ChildByFieldName("arguments")
	line := int(call.StartPosition().Row + 1)

	switch {
	case pyCmdSinks[callee]:
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "cmd_exec"}, true
	case pySubprocessSinks[callee]:
		if pyKeywordIsTrue(args, "shell", source) || pyArgsInvokeShell(args, source) {
			return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "cmd_exec"}, true
		}
		return SinkHit{}, false
	case callee == "pickle.loads" || callee == "pickle.load":
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "deserialization"}, true
	case callee == "yaml.load":
		if pyHasSafeYAMLLoader(args, source) {
			return SinkHit{}, false
		}
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "deserialization"}, true
	case callee == "render_template_string" || strings.HasSuffix(callee, ".render_template_string"):
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "template_inj"}, true
	case pySSRFSinks[callee]:
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "ssrf"}, true
	case strings.HasSuffix(callee, ".execute") || strings.HasSuffix(callee, ".executemany"):
		if args == nil || args.NamedChildCount() == 0 {
			return SinkHit{}, false
		}
		first := args.NamedChild(0)
		if isPlainPyString(first) {
			return SinkHit{}, false
		}
		return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "sql_concat"}, true
	case callee == "open" || callee == "os.path.join":
		if args == nil || args.NamedChildCount() == 0 {
			return SinkHit{}, false
		}
		if pyArgsContainDynamicExpr(args) {
			return SinkHit{FuncSymbol: funcRef, Line: line, Callee: callee, Kind: "path_traversal"}, true
		}
		return SinkHit{}, false
	default:
		return SinkHit{}, false
	}
}

func pyArgsInvokeShell(args *sitter.Node, source []byte) bool {
	if args == nil || args.NamedChildCount() == 0 {
		return false
	}
	first := args.NamedChild(0)
	if first.Kind() != "list" && first.Kind() != "tuple" {
		return false
	}
	hasShell, hasCmdFlag := false, false
	for i := range first.NamedChildCount() {
		tok := strings.ToLower(strings.Trim(strings.TrimSpace(nodeText(first.NamedChild(i), source)), `"'`))
		switch tok {
		case "sh", "/bin/sh", "bash", "/bin/bash", "dash", "cmd", "cmd.exe":
			hasShell = true
		case "-c", "/c":
			hasCmdFlag = true
		}
	}
	return hasShell && hasCmdFlag
}

func pyKeywordIsTrue(args *sitter.Node, name string, source []byte) bool {
	if args == nil {
		return false
	}
	for i := range args.NamedChildCount() {
		child := args.NamedChild(i)
		if child.Kind() != "keyword_argument" {
			continue
		}
		if nodeText(child.ChildByFieldName("name"), source) == name {
			return strings.TrimSpace(nodeText(child.ChildByFieldName("value"), source)) == "True"
		}
	}
	return false
}

func pyHasSafeYAMLLoader(args *sitter.Node, source []byte) bool {
	if args == nil {
		return false
	}
	for i := range args.NamedChildCount() {
		child := args.NamedChild(i)
		if child.Kind() == "keyword_argument" && nodeText(child.ChildByFieldName("name"), source) == "Loader" {
			val := nodeText(child.ChildByFieldName("value"), source)
			return strings.Contains(val, "SafeLoader") || strings.Contains(val, "BaseLoader")
		}
		if i == 1 && child.Kind() != "keyword_argument" {
			val := nodeText(child, source)
			return strings.Contains(val, "SafeLoader") || strings.Contains(val, "BaseLoader")
		}
	}
	return false
}

func isPlainPyString(node *sitter.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind() != "string" {
		return false
	}
	for i := range node.NamedChildCount() {
		if node.NamedChild(i).Kind() == "interpolation" {
			return false
		}
	}
	return true
}

func pyArgsContainDynamicExpr(args *sitter.Node) bool {
	for i := range args.NamedChildCount() {
		child := args.NamedChild(i)
		if child.Kind() == "keyword_argument" {
			continue
		}
		if !isPlainPyString(child) {
			return true
		}
	}
	return false
}

func scanRegexSignals(filePath string, source []byte) []sandbox.StaticSignal {
	lines := strings.Split(string(source), "\n")
	var out []sandbox.StaticSignal
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, rule := range staticRegexRules {
			if rule.pattern.MatchString(line) {
				out = append(out, sandbox.StaticSignal{
					Path:      filePath,
					StartLine: idx + 1,
					EndLine:   idx + 1,
					RuleID:    rule.id,
					Severity:  rule.severity,
					Message:   rule.message,
					Source:    "regex",
				})
			}
		}
	}
	slices.SortFunc(out, func(a, b sandbox.StaticSignal) int {
		if a.StartLine != b.StartLine {
			return a.StartLine - b.StartLine
		}
		return strings.Compare(a.RuleID, b.RuleID)
	})
	return out
}
