import { useMemo, useState } from "react";
import { CheckCheck, RotateCcw, Send, Wrench } from "lucide-react";

import { BentoGrid, BentoItem } from "../fx/Bento";
import { SlidingNumber } from "../fx/SlidingNumber";
import { StatusBadge } from "../fx/StatusBadge";
import { Tabs } from "../fx/Tabs";
import type { TabItem } from "../fx/Tabs";
import { changeKindMeta, dispositionMeta, evidenceMeta, severityMeta, validityMeta } from "../lib/status";
import { Button, join } from "./ui";

export interface CoverageDimensionView {
  name: string;
  numerator: number;
  denominator: number;
  gap_reasons: readonly string[] | null;
}

export interface FindingBoardRow {
  occurrence_id: string;
  task_id: string;
  revision_id: string;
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
  latest_patch_art_id?: string;
}

export interface FindingsBoardProps {
  findings: readonly FindingBoardRow[];
  dimensions: readonly CoverageDimensionView[];
  resolvedCount: number;
  restrictedClosedCount: number;
  currentRevisionID?: string | null;
  selectedID?: string | null;
  onCreateRepair?: (row: FindingBoardRow) => void;
  onSubmitVerify?: (row: FindingBoardRow) => void;
  onAcceptRepair?: (row: FindingBoardRow) => void;
  onReopenFinding?: (row: FindingBoardRow) => void;
  onSelectFinding?: (row: FindingBoardRow) => void;
}

const filters = ["all", "pending", "confirmed", "fixing", "verifying", "resolved", "excluded", "restricted_closed"] as const;
type Filter = (typeof filters)[number];

/**
 * FindingsBoard：问题总览板。
 * 顶部是五维真实覆盖的便当盒大数字（分子/分母逐位滚动），下方是七态筛选与问题表；
 * 所有状态一律渲染成中文徽章 + 图标 + 语义色，原始枚举只留在悬停提示里。
 */
export function FindingsBoard({
  findings,
  dimensions,
  resolvedCount,
  restrictedClosedCount,
  currentRevisionID,
  selectedID,
  onCreateRepair,
  onSubmitVerify,
  onAcceptRepair,
  onReopenFinding,
  onSelectFinding,
}: FindingsBoardProps) {
  const [filter, setFilter] = useState<Filter>("all");

  const visible = useMemo(
    () => (filter === "all" ? findings : findings.filter((row) => row.disposition === filter)),
    [findings, filter],
  );

  const tabItems: TabItem<Filter>[] = filters.map((key) => ({
    key,
    label: key === "all" ? `全部 ${findings.length}` : dispositionMeta(key).label,
  }));

  return (
    <section aria-label="安全问题总览板" className="space-y-3">
      <BentoGrid>
        {dimensions.map((dimension) => {
          const complete = dimension.denominator > 0 && dimension.numerator === dimension.denominator;
          return (
            <BentoItem key={dimension.name} span={2} className="justify-between">
              <span className="text-[11px] font-medium tracking-wide text-fg-faint">{dimension.name}</span>
              <span className="flex items-baseline gap-1">
                <SlidingNumber
                  value={dimension.numerator}
                  className={join("font-display text-[26px] leading-none font-semibold", complete ? "text-ok" : "text-fg")}
                />
                <span className="num text-sm text-fg-ghost">/</span>
                <SlidingNumber value={dimension.denominator} className="font-display text-sm leading-none text-fg-faint" />
              </span>
              <span className={join("text-[10.5px]", dimension.denominator === 0 ? "text-fg-ghost" : complete ? "text-ok" : "text-warn")}>
                {dimension.denominator === 0 ? "无适用项" : complete ? "已全覆盖" : `缺 ${dimension.denominator - dimension.numerator} 项`}
              </span>
              {(dimension.gap_reasons ?? []).length > 0 && (
                <span className="truncate text-[10px] text-fg-ghost" title={(dimension.gap_reasons ?? []).join("；")}>
                  {(dimension.gap_reasons ?? [])[0]}
                </span>
              )}
            </BentoItem>
          );
        })}
        <BentoItem span={2} className="justify-between">
          <span className="text-[11px] font-medium tracking-wide text-fg-faint">闭环计数</span>
          <span className="flex items-baseline gap-3">
            <span className="flex items-baseline gap-1">
              <SlidingNumber value={resolvedCount} className="font-display text-[26px] leading-none font-semibold text-ok" />
              <span className="text-[11px] text-fg-faint">已解决</span>
            </span>
            <span className="flex items-baseline gap-1">
              <SlidingNumber value={restrictedClosedCount} className="font-display text-[26px] leading-none font-semibold text-warn" />
              <span className="text-[11px] text-fg-faint">受限关闭</span>
            </span>
          </span>
          <span className="text-[10.5px] text-fg-ghost">受限关闭单独统计，绝不混入已解决</span>
        </BentoItem>
      </BentoGrid>

      <Tabs id="findings-filter" items={tabItems} value={filter} onChange={setFilter} className="flex-wrap" />

      {visible.length === 0 ? (
        <p className="rounded-[10px] border border-line bg-pill/40 px-3 py-6 text-center text-xs text-fg-ghost">
          当前筛选条件下暂无安全问题实例。
        </p>
      ) : (
        <div className="overflow-x-auto rounded-[12px] border border-line bg-card/70">
          <table className="w-full min-w-[720px] text-left text-xs">
            <thead className="border-b border-line bg-pill/60 text-[11px] text-fg-subtle">
              <tr>
                <th className="px-3 py-2 font-medium">证据 / 严重度</th>
                <th className="px-3 py-2 font-medium">问题与位置</th>
                <th className="px-3 py-2 font-medium">状态</th>
                <th className="px-3 py-2 text-right font-medium">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {visible.map((row) => {
                const selected = row.occurrence_id === selectedID;
                return (
                  <tr
                    key={row.occurrence_id}
                    onClick={() => onSelectFinding?.(row)}
                    className={join(
                      "cursor-pointer transition-colors hover:bg-hover",
                      selected && "bg-accent-soft/40",
                    )}
                  >
                    <td className="px-3 py-2">
                      <div className="flex flex-wrap items-center gap-1">
                        <StatusBadge meta={evidenceMeta(row.evidence_level)} />
                        <StatusBadge meta={severityMeta(row.severity)} />
                        {row.variant_round > 0 && (
                          <span className="num rounded-full border border-line bg-pill px-1.5 text-[10px] text-fg-faint">
                            第 {row.variant_round} 轮变体
                          </span>
                        )}
                      </div>
                    </td>
                    <td className="px-3 py-2">
                      <div className="font-medium text-fg">{row.title}</div>
                      <div className="font-mono text-[10.5px] text-fg-subtle">
                        {row.file_path}:{row.start_line}-{row.end_line} · {row.vuln_class}
                      </div>
                    </td>
                    <td className="px-3 py-2">
                      <div className="flex flex-wrap items-center gap-1">
                        <StatusBadge meta={dispositionMeta(row.disposition)} />
                        <StatusBadge meta={changeKindMeta(row.change_kind)} />
                        {currentRevisionID && row.revision_id !== currentRevisionID && (
                          <span className="rounded-full border border-warn/40 bg-warn/10 px-1.5 text-[10px] text-warn" title={`来源版本 ${row.revision_id}`}>
                            旧版修复单
                          </span>
                        )}
                        {row.validity !== "valid" && <StatusBadge meta={validityMeta(row.validity)} />}
                      </div>
                    </td>
                    <td className="px-3 py-2 text-right" onClick={(event) => event.stopPropagation()}>
                      <div className="inline-flex items-center gap-1">
                        {row.disposition === "confirmed" && onCreateRepair && (
                          <Button
                            variant="secondary"
                            size="small"
                            disabled={!row.latest_patch_art_id}
                            title={row.latest_patch_art_id ? "使用已验证补丁创建隔离 Worktree 修复单" : "请先在「补丁判据」填入补丁并通过 E4 验证"}
                            onClick={() => onCreateRepair(row)}
                          >
                            <Wrench className="size-3" aria-hidden="true" />
                            转 Coding 修复
                          </Button>
                        )}
                        {row.disposition === "fixing" && onSubmitVerify && (
                          <Button variant="secondary" size="small" onClick={() => onSubmitVerify(row)}>
                            <Send className="size-3" aria-hidden="true" />
                            提交验证
                          </Button>
                        )}
                        {row.disposition === "verifying" && onAcceptRepair && (
                          <Button variant="primary" size="small" onClick={() => onAcceptRepair(row)}>
                            <CheckCheck className="size-3" aria-hidden="true" />
                            验收关单
                          </Button>
                        )}
                        {(row.disposition === "excluded" || row.disposition === "resolved" || row.disposition === "restricted_closed") &&
                          onReopenFinding && (
                            <Button variant="ghost" size="small" onClick={() => onReopenFinding(row)}>
                              <RotateCcw className="size-3" aria-hidden="true" />
                              重开
                            </Button>
                          )}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
