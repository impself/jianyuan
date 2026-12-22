import { useState } from "react";
import { Wrench } from "lucide-react";

import { Button, Chip } from "./ui";

export interface CoverageDimensionView {
  name: string;
  numerator: number;
  denominator: number;
  gap_reasons: readonly string[] | null;
}

export interface FindingBoardRow {
  occurrence_id: string;
  title: string;
  vuln_class: string;
  file_path: string;
  start_line: number;
  end_line: number;
  disposition: string;
  change_kind: string;
  validity: string;
  evidence_level: string;
  severity: string;
  variant_round: number;
}

export interface FindingsBoardProps {
  findings: readonly FindingBoardRow[];
  dimensions: readonly CoverageDimensionView[];
  resolvedCount: number;
  restrictedClosedCount: number;
  onCreateRepair?: (occurrenceID: string) => void;
  onSelectFinding?: (row: FindingBoardRow) => void;
}

const dispositionFilters = [
  "all", "pending", "confirmed", "excluded", "fixing", "verifying", "resolved", "restricted_closed",
] as const;

function severityTone(sev: string): "bad" | "warn" | "accent" | "neutral" {
  if (sev === "critical" || sev === "high") return "bad";
  if (sev === "medium") return "warn";
  return "neutral";
}

/** FindingsBoard：阶段 5 问题总览板（7 状态筛选、五维分子/分母覆盖条、受限关闭单列统计与一键转 Coding 修复）。 */
export function FindingsBoard({
  findings,
  dimensions,
  resolvedCount,
  restrictedClosedCount,
  onCreateRepair,
  onSelectFinding,
}: FindingsBoardProps) {
  const [filter, setFilter] = useState<(typeof dispositionFilters)[number]>("all");
  const visible = filter === "all" ? findings : findings.filter((f) => f.disposition === filter);

  return (
    <section aria-label="安全问题总览板" className="space-y-3 rounded-[10px] border border-line bg-card/80 p-3 text-xs">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="font-medium text-fg">五维真实覆盖</span>
        {dimensions.map((d) => (
          <Chip
            key={d.name}
            tone={d.denominator > 0 && d.numerator === d.denominator ? "ok" : "warn"}
            title={(d.gap_reasons ?? []).join("；")}
          >
            {d.name} {d.numerator}/{d.denominator}
          </Chip>
        ))}
        <span className="flex-1" />
        <Chip tone="ok">已解决 {resolvedCount}</Chip>
        <Chip tone="warn">受限关闭 {restrictedClosedCount}</Chip>
      </div>

      <div className="flex flex-wrap items-center gap-1">
        {dispositionFilters.map((st) => (
          <Button
            key={st}
            variant={filter === st ? "primary" : "ghost"}
            size="small"
            onClick={() => setFilter(st)}
          >
            {st}
          </Button>
        ))}
      </div>

      {visible.length === 0 ? (
        <p className="text-[11px] text-fg-ghost">当前筛选条件下暂无安全问题实例。</p>
      ) : (
        <div className="max-h-56 overflow-y-auto rounded-[8px] border border-line">
          <table className="w-full text-left text-[11px]">
            <thead className="bg-pill/60 text-fg-subtle">
              <tr>
                <th className="px-2 py-1">证据 / 严重度</th>
                <th className="px-2 py-1">标题与位置</th>
                <th className="px-2 py-1">状态 / 变化</th>
                <th className="px-2 py-1 text-right">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {visible.map((row) => (
                <tr key={row.occurrence_id} className="hover:bg-pill/40">
                  <td className="px-2 py-1">
                    <div className="flex items-center gap-1">
                      <Chip tone="accent">{row.evidence_level}</Chip>
                      <Chip tone={severityTone(row.severity)}>{row.severity}</Chip>
                      {row.variant_round > 0 && <Chip tone="neutral">V{row.variant_round}</Chip>}
                    </div>
                  </td>
                  <td className="px-2 py-1">
                    <button
                      type="button"
                      className="text-left hover:text-accent"
                      onClick={() => onSelectFinding?.(row)}
                    >
                      <div className="font-medium text-fg">{row.title}</div>
                      <div className="font-mono text-[10px] text-fg-subtle">
                        {row.file_path}:{row.start_line}-{row.end_line} · {row.vuln_class}
                      </div>
                    </button>
                  </td>
                  <td className="px-2 py-1">
                    <div className="flex items-center gap-1">
                      <Chip tone="neutral">{row.disposition}</Chip>
                      <span className="text-[10px] text-fg-ghost">{row.change_kind}/{row.validity}</span>
                    </div>
                  </td>
                  <td className="px-2 py-1 text-right">
                    {row.disposition === "confirmed" && onCreateRepair && (
                      <Button variant="secondary" size="small" onClick={() => onCreateRepair(row.occurrence_id)}>
                        <Wrench className="size-3" aria-hidden="true" />
                        转 Coding 修复
                      </Button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
