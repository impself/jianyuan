package coding

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	maxSignalBytes = 16 << 20
	maxSignalBoost = 25.0
)

// SignalStore 在内存中按项目保存用户导入的覆盖率/活跃度正向加权信号（供预览与编码会话共享）。
type SignalStore struct {
	mu      sync.RWMutex
	entries map[string]*RuntimeSignals
}

func NewSignalStore() *SignalStore {
	return &SignalStore{entries: make(map[string]*RuntimeSignals)}
}

func (s *SignalStore) Set(projectID string, sig *RuntimeSignals) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sig == nil {
		delete(s.entries, projectID)
		return
	}
	s.entries[projectID] = sig
}

func (s *SignalStore) Get(projectID string) *RuntimeSignals {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.entries[projectID]
}

// RuntimeSignals 保存外部覆盖率或线上活跃度导入结果，仅作为排序正向加权依据。
// 未命中或值为 0 的条目绝不用于判定死代码。
type RuntimeSignals struct {
	Source  string             `json:"source"`
	Files   map[string]float64 `json:"files"`
	Symbols map[string]float64 `json:"symbols"`
}

// ImportCoverageSignals 读取覆盖率或活跃度清单并按内容/扩展名自动解析。
func ImportCoverageSignals(filePath string) (*RuntimeSignals, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("coding: stat coverage signals: %w", err)
	}
	if info.Size() > maxSignalBytes {
		return nil, fmt.Errorf("coding: coverage signals exceed %d bytes", maxSignalBytes)
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("coding: read coverage signals: %w", err)
	}
	format := detectSignalFormat(filePath, data)
	return ParseCoverageSignals(format, data)
}

// ParseCoverageSignals 解析 json、pytest-cov、gocover 或 lcov 活跃度文本。
func ParseCoverageSignals(format string, data []byte) (*RuntimeSignals, error) {
	if len(data) > maxSignalBytes {
		return nil, fmt.Errorf("coding: coverage signals exceed %d bytes", maxSignalBytes)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json", "pytest-cov":
		return parseJSONSignals(data)
	case "gocover":
		return parseGoCoverSignals(data)
	case "lcov":
		return parseLCOVSignals(data)
	default:
		return nil, fmt.Errorf("coding: unsupported coverage format %q", format)
	}
}

// Boost 返回给定文件与符号的正向加权分值；零命中或空集合返回 0。
func (s *RuntimeSignals) Boost(filePath, symbolRef string) float64 {
	if s == nil {
		return 0
	}
	norm := normalizeRelPath(filePath)
	weight := s.Files[norm]
	if symbolRef != "" {
		if symWeight := s.Symbols[symbolRef]; symWeight > weight {
			weight = symWeight
		} else if left, right, ok := strings.Cut(symbolRef, "::"); ok {
			if symWeight := s.Symbols[normalizeRelPath(left)+"::"+right]; symWeight > weight {
				weight = symWeight
			}
		}
	}
	if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
		return 0
	}
	return min(maxSignalBoost, 5*math.Log1p(weight))
}

func detectSignalFormat(filePath string, data []byte) string {
	trimmed := strings.TrimSpace(string(data))
	ext := strings.ToLower(filepath.Ext(filePath))
	switch {
	case ext == ".json" || strings.HasPrefix(trimmed, "{"):
		return "json"
	case strings.HasPrefix(trimmed, "mode:"):
		return "gocover"
	case ext == ".info" || strings.HasPrefix(trimmed, "TN:") || strings.HasPrefix(trimmed, "SF:"):
		return "lcov"
	default:
		return "gocover"
	}
}

func parseJSONSignals(data []byte) (*RuntimeSignals, error) {
	var raw struct {
		Source  string                     `json:"source"`
		Files   map[string]json.RawMessage `json:"files"`
		Symbols map[string]float64         `json:"symbols"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("coding: decode coverage json: %w", err)
	}
	out := &RuntimeSignals{
		Source:  strings.TrimSpace(raw.Source),
		Files:   make(map[string]float64, len(raw.Files)),
		Symbols: make(map[string]float64, len(raw.Symbols)),
	}
	isPytest := false
	for p, value := range raw.Files {
		weight, pytestEntry, err := decodeFileWeight(value)
		if err != nil {
			return nil, fmt.Errorf("coding: file %q: %w", p, err)
		}
		if pytestEntry {
			isPytest = true
		}
		if err := addSignal(out.Files, normalizeRelPath(p), weight); err != nil {
			return nil, fmt.Errorf("coding: file %q: %w", p, err)
		}
	}
	for sym, weight := range raw.Symbols {
		if err := addSignal(out.Symbols, strings.TrimSpace(sym), weight); err != nil {
			return nil, fmt.Errorf("coding: symbol %q: %w", sym, err)
		}
	}
	if out.Source == "" {
		if isPytest {
			out.Source = "pytest-cov"
		} else {
			out.Source = "json"
		}
	}
	return out, nil
}

func decodeFileWeight(raw json.RawMessage) (float64, bool, error) {
	var num float64
	if err := json.Unmarshal(raw, &num); err == nil {
		return num, false, nil
	}
	var entry struct {
		Summary *struct {
			CoveredLines float64 `json:"covered_lines"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil || entry.Summary == nil {
		return 0, false, errors.New("expected numeric weight or pytest-cov summary.covered_lines")
	}
	return entry.Summary.CoveredLines, true, nil
}

func parseGoCoverSignals(data []byte) (*RuntimeSignals, error) {
	out := &RuntimeSignals{Source: "gocover", Files: map[string]float64{}, Symbols: map[string]float64{}}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("coding: invalid gocover line %q", line)
		}
		filePart, _, ok := strings.Cut(fields[0], ":")
		if !ok {
			return nil, fmt.Errorf("coding: invalid gocover entry %q", fields[0])
		}
		count, err := strconv.ParseFloat(fields[2], 64)
		if err != nil {
			return nil, fmt.Errorf("coding: invalid gocover hit count %q: %w", fields[2], err)
		}
		if err := addSignal(out.Files, normalizeRelPath(filePart), count); err != nil {
			return nil, fmt.Errorf("coding: gocover %q: %w", filePart, err)
		}
	}
	return out, nil
}

func parseLCOVSignals(data []byte) (*RuntimeSignals, error) {
	out := &RuntimeSignals{Source: "lcov", Files: map[string]float64{}, Symbols: map[string]float64{}}
	currentFile := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "SF:"):
			currentFile = normalizeRelPath(strings.TrimPrefix(line, "SF:"))
		case strings.HasPrefix(line, "DA:") && currentFile != "":
			parts := strings.Split(strings.TrimPrefix(line, "DA:"), ",")
			if len(parts) < 2 {
				continue
			}
			hits, err := strconv.ParseFloat(parts[1], 64)
			if err != nil {
				return nil, fmt.Errorf("coding: invalid lcov DA line %q: %w", line, err)
			}
			if err := addSignal(out.Files, currentFile, hits); err != nil {
				return nil, fmt.Errorf("coding: lcov %q: %w", currentFile, err)
			}
		case strings.HasPrefix(line, "FNDA:") && currentFile != "":
			hitsStr, fnName, ok := strings.Cut(strings.TrimPrefix(line, "FNDA:"), ",")
			if !ok {
				continue
			}
			hits, err := strconv.ParseFloat(hitsStr, 64)
			if err != nil {
				return nil, fmt.Errorf("coding: invalid lcov FNDA line %q: %w", line, err)
			}
			symKey := currentFile + "::" + strings.TrimSpace(fnName)
			if err := addSignal(out.Symbols, symKey, hits); err != nil {
				return nil, fmt.Errorf("coding: lcov symbol %q: %w", symKey, err)
			}
		case line == "end_of_record":
			currentFile = ""
		}
	}
	return out, nil
}

func addSignal(dst map[string]float64, key string, weight float64) error {
	if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
		return fmt.Errorf("coverage weight must be finite and non-negative, got %v", weight)
	}
	if key == "" || weight == 0 {
		return nil
	}
	dst[key] += weight
	return nil
}
