// Command yuanjian-eval 是物理隔离的离线评测与指标复算 CLI。
// 仅读写独立的 <EVAL_DIR>/eval.db（4 张离线表），绝不连接在线 yuanjian.db，也不触发模型调用。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	evalDir := flag.String("eval-dir", "", "isolated evaluation directory containing eval.db")
	appSHA := flag.String("app-sha256", "", "candidate bundle executable SHA-256")
	inputJSON := flag.String("input", "", "optional bundle JSON to import into eval.db before scoring")
	reportOut := flag.String("report-out", "", "optional JSON report output path")
	mdOut := flag.String("md-out", "", "optional Markdown report output path")
	reviewer := flag.String("reviewer", "independent-evaluator", "reviewer signature stored in eval_metrics")
	verifyFiles := flag.Bool("verify-files", true, "verify raw_artifact_path files exist and are non-empty")
	flag.Parse()

	if strings.TrimSpace(*evalDir) == "" {
		fmt.Fprintln(os.Stderr, "error: --eval-dir is required")
		os.Exit(2)
	}
	if strings.TrimSpace(*appSHA) == "" {
		fmt.Fprintln(os.Stderr, "error: --app-sha256 is required")
		os.Exit(2)
	}

	ctx := context.Background()
	db, err := openEvalDB(*evalDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer db.close()

	codingByLang := map[string][]codingGroupPayload{}
	if strings.TrimSpace(*inputJSON) != "" {
		raw, err := os.ReadFile(*inputJSON)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: read --input: %v\n", err)
			os.Exit(1)
		}
		var bundle evalBundle
		if err := json.Unmarshal(raw, &bundle); err != nil {
			fmt.Fprintf(os.Stderr, "error: decode --input: %v\n", err)
			os.Exit(1)
		}
		if bundle.Run.AppSHA256 == "" {
			bundle.Run.AppSHA256 = *appSHA
		}
		if _, err := db.importBundle(ctx, bundle); err != nil {
			fmt.Fprintf(os.Stderr, "error: import bundle: %v\n", err)
			os.Exit(1)
		}
		if len(bundle.CodingGroups) > 0 {
			codingByLang[strings.ToLower(bundle.Run.Language)] = bundle.CodingGroups
		}
	}

	runs, err := db.loadRuns(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: load runs: %v\n", err)
		os.Exit(1)
	}
	rep := evalReport{
		AppSHA256:   *appSHA,
		EvalDir:     *evalDir,
		OverallPass: len(runs) > 0,
	}
	for _, run := range runs {
		cases, obs, err := db.loadCasesAndObs(ctx, run.EvalID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: load cases for %s: %v\n", run.EvalID, err)
			os.Exit(1)
		}
		var runMetrics []metricResult
		if run.Language == "all" || run.Language == "cross" {
			runMetrics = append(runMetrics,
				computeSimpleRateMetric("M05", run.Language, "interrupt", minInterruptCases, 1.0, cases, obs, *verifyFiles),
				computeSimpleRateMetric("M06", run.Language, "isolation", 1, 1.0, cases, obs, *verifyFiles),
			)
		} else {
			runMetrics = append(runMetrics, computeSecurityMetrics(run.Language, cases, obs, *verifyFiles)...)
			m04, deltas := computeCodingM04(run.Language, codingByLang[run.Language], *verifyFiles)
			runMetrics = append(runMetrics, m04)
			rep.GroupDeltas = append(rep.GroupDeltas, deltas...)
		}
		if err := db.saveMetrics(ctx, run.EvalID, runMetrics, *reviewer); err != nil {
			fmt.Fprintf(os.Stderr, "error: save metrics: %v\n", err)
			os.Exit(1)
		}
		for _, m := range runMetrics {
			if m.Status != statusPass {
				rep.OverallPass = false
			}
			rep.Metrics = append(rep.Metrics, m)
		}
	}
	if len(runs) == 0 {
		rep.OverallPass = false
		rep.Metrics = append(rep.Metrics, metricResult{
			Code: "ALL", Language: "none", Threshold: "M01..M06", Status: statusInsufficient,
			Reason: "eval.db 中尚无任何独立评测运行记录",
		})
	}

	jsonBytes, _ := json.MarshalIndent(rep, "", "  ")
	if strings.TrimSpace(*reportOut) != "" {
		if err := writeEvalOutput(*reportOut, jsonBytes); err != nil {
			fmt.Fprintf(os.Stderr, "error: write --report-out: %v\n", err)
			os.Exit(1)
		}
	}
	if strings.TrimSpace(*mdOut) != "" {
		if err := writeEvalOutput(*mdOut, []byte(renderEvalMarkdown(rep))); err != nil {
			fmt.Fprintf(os.Stderr, "error: write --md-out: %v\n", err)
			os.Exit(1)
		}
	}
	fmt.Println(string(jsonBytes))
	if !rep.OverallPass {
		os.Exit(1)
	}
}

func writeEvalOutput(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
