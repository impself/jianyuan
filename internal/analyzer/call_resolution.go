package analyzer

import (
	"path"
	"slices"
	"strings"
)

func bindCall(caller *callSymbol, call string, candidates []*callSymbol) (*callSymbol, string, bool) {
	var best *callSymbol
	score := 0
	ambiguous := false
	target := importedName(caller.file, call)
	for _, candidate := range candidates {
		rank := callRank(caller, call, target, candidate)
		switch {
		case rank > score:
			best, score, ambiguous = candidate, rank, false
		case rank > 0 && rank == score:
			ambiguous = true
		}
	}
	if ambiguous {
		return nil, "", true
	}
	if best == nil {
		return nil, "", unresolvedReceiver(caller.file, call, target)
	}
	if score >= 3 {
		return best, "exact", false
	}
	return best, "heuristic", false
}

func callRank(caller *callSymbol, call, target string, candidate *callSymbol) int {
	from, to := caller.file, candidate.file
	owner, _, _ := strings.CutLast(caller.name, ".")
	receiver, member, qualified := strings.CutLast(call, ".")
	if !qualified {
		member = call
	}
	switch from.language {
	case "java":
		if target == joinQualified(to.pkg, candidate.name) ||
			(from.pkg == to.pkg && call == candidate.name) {
			return 3
		}
		if from.pkg == to.pkg && (!qualified || receiver == "this") &&
			candidate.name == joinQualified(owner, member) {
			return 4
		}
	case "go":
		samePackage := from.pkg == to.pkg && path.Dir(from.path) == path.Dir(to.path)
		if candidate.name == call && (samePackage && (!qualified || candidate.kind == "method")) {
			return 4
		}
		aliasPath := from.imports[receiver]
		if aliasPath == "" && receiver == to.pkg && slices.Contains(from.implicitGoImports, to.goImport) {
			aliasPath = to.goImport
		}
		if qualified && aliasPath != "" && aliasPath == to.goImport && candidate.name == member && candidate.kind == "function" {
			return 3
		}
	case "python":
		if from == to {
			if (!qualified || receiver == "self" || receiver == "cls") && candidate.name == joinQualified(owner, member) {
				return 4
			}
			if target == call && candidate.name == call {
				return 3
			}
		}
		module := strings.TrimSuffix(to.path, path.Ext(to.path))
		module = strings.TrimSuffix(module, "/__init__")
		if target == joinQualified(strings.ReplaceAll(module, "/", "."), candidate.name) &&
			hasImport(from, call) {
			return 3
		}
	case "c", "cpp":
		if candidate.fileLocal && from != to {
			return 0
		}
		if qualified {
			if candidate.name == call {
				return 3
			}
			return 0
		}
		if owner != "" && candidate.name == joinQualified(owner, call) {
			return 4
		}
		if candidate.name != call {
			return 0
		}
		if from == to {
			return 3
		}
		stem := strings.TrimSuffix(to.path, path.Ext(to.path))
		for _, include := range from.includes {
			header := strings.TrimSuffix(include, path.Ext(include))
			if stem == header || stem == path.Join(path.Dir(from.path), header) {
				return 2
			}
		}
		return 1
	}
	return 0
}

func importedName(file *graphFile, name string) string {
	first, suffix, _ := strings.Cut(name, ".")
	if target, found := file.imports[first]; found {
		return joinQualified(target, suffix)
	}
	return name
}

func hasImport(file *graphFile, name string) bool {
	first, _, _ := strings.Cut(name, ".")
	_, ok := file.imports[first]
	return ok
}

func unresolvedReceiver(file *graphFile, call, target string) bool {
	receiver, _, qualified := strings.CutLast(call, ".")
	if !qualified || target != call {
		return false
	}
	switch file.language {
	case "go":
		for _, name := range file.implicitGoImports {
			if path.Base(name) == receiver {
				return false
			}
		}
		return true
	case "python":
		return !hasImport(file, call)
	case "java":
		first, _, _ := strings.Cut(receiver, ".")
		return first == strings.ToLower(first)
	default:
		return false
	}
}
