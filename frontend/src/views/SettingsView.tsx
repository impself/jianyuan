import { useEffect, useState } from "react";
import type { FormEvent } from "react";
import { motion } from "framer-motion";
import { Check, Container, KeyRound, Monitor, Moon, RefreshCw, ShieldCheck, Sun, Terminal } from "lucide-react";
import { toast } from "sonner";

import { CodingService, SandboxService } from "../../bindings/yuanjian/internal/app";
import type { ModelConfig } from "../../bindings/yuanjian/internal/app";
import type { RuntimeInfo, SkillDocument } from "../../bindings/yuanjian/internal/sandbox";
import { Banner, Button, Chip, Field, PageHeader, SectionCard, fieldClass, join, monoFieldClass } from "../components/ui";
import { describeError } from "../lib/errors";
import { defaultModelAPI, modelAPIOptions, modelPresets } from "../lib/modelPresets";
import { Metal } from "../fx/Metal";
import { SlidingNumber } from "../fx/SlidingNumber";
import { SpotlightCard } from "../fx/SpotlightCard";
import { schemeMeta, useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

const defaultAPI = defaultModelAPI;
const apiOptions = modelAPIOptions;
const presets = modelPresets;

const schemeCards: readonly { key: "dark" | "light"; subtitle: string; side: string; canvas: string }[] = [
  { key: "dark", subtitle: "熏黑光学磨砂 · 高对比", side: "#06070b", canvas: "#0a0c12" },
  { key: "light", subtitle: "通透琉璃 · 像打磨过的玻璃", side: "#eaf1fb", canvas: "#f5f9ff" },
];

function withDefaultAPI(config: ModelConfig): ModelConfig {
  return config.API === "" ? { ...config, API: defaultAPI } : config;
}

function formatCount(value: number): string {
  return value.toLocaleString("zh-CN");
}

/** SettingsView 配置外观主题、模型与加密密钥，并展示真实用量表。 */
export function SettingsView() {
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const providers = useWorkspaceStore((store) => store.providers);
  const usage = useWorkspaceStore((store) => store.usage);
  const saveModelConfig = useWorkspaceStore((store) => store.saveModelConfig);
  const saveProviderKey = useWorkspaceStore((store) => store.saveProviderKey);
  const refreshUsage = useWorkspaceStore((store) => store.refreshUsage);
  const theme = useLayoutStore((store) => store.theme);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const setTheme = useLayoutStore((store) => store.setTheme);

  const project = useWorkspaceStore((store) => store.project);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);

  const [form, setForm] = useState<ModelConfig | null>(null);
  const [keyProvider, setKeyProvider] = useState<string | null>(null);
  const [apiKey, setApiKey] = useState("");
  const [runtime, setRuntime] = useState<RuntimeInfo | null>(null);
  const [runtimeBusy, setRuntimeBusy] = useState(false);
  const [skillPath, setSkillPath] = useState("");
  const [skillResult, setSkillResult] = useState<SkillDocument | null>(null);
  const [skillError, setSkillError] = useState<string | null>(null);
  const [semgrepRulePath, setSemgrepRulePath] = useState("");
  const [gatePreset, setGatePreset] = useState<string>(project?.GatePreset ?? "personal");
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    setGatePreset(project?.GatePreset ?? "personal");
  }, [project?.ProjectID, project?.GatePreset]);

  useEffect(() => {
    let cancelled = false;
    setRuntimeBusy(true);
    void SandboxService.DetectRuntime()
      .then((info) => {
        if (!cancelled) setRuntime(info);
      })
      .catch(() => {
        if (!cancelled) setRuntime(null);
      })
      .finally(() => {
        if (!cancelled) setRuntimeBusy(false);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const refreshRuntime = async (): Promise<void> => {
    setRuntimeBusy(true);
    try {
      setRuntime(await SandboxService.DetectRuntime());
    } catch (cause) {
      setError(describeError(cause));
    } finally {
      setRuntimeBusy(false);
    }
  };

  const inspectSkill = async (): Promise<void> => {
    if (skillPath.trim() === "") return;
    setSkillError(null);
    setSkillResult(null);
    try {
      setSkillResult(await SandboxService.InspectSkill(skillPath.trim()));
    } catch (cause) {
      setSkillError(describeError(cause));
    }
  };

  const saveGatePreset = async (preset: string): Promise<void> => {
    if (project === null) return;
    await run(async () => {
      await CodingService.UpdateGatePreset(project.ProjectID, preset);
      setGatePreset(preset);
      await openPath(project.RootPath);
    }, `已将项目「${project.Name}」的交付门禁切换为 ${preset}。`);
  };

  const runSemgrep = async (): Promise<void> => {
    if (project === null || semgrepRulePath.trim() === "") return;
    await run(async () => {
      const res = await SandboxService.ScanLocalRules(project.ProjectID, semgrepRulePath.trim());
      toast.success(
        res?.skipped_reason
          ? `Semgrep 已跳过：${res.skipped_reason}`
          : `Semgrep 完成：命中 ${(res?.signals ?? []).length} 条`,
      );
      setTerminalOpen(true);
    }, "已完成容器化 Semgrep 局部规则扫描。");
  };

  const current = withDefaultAPI(form ?? modelConfig);
  const providerInput = keyProvider ?? current.Provider;
  const dirty =
    form !== null &&
    (form.Provider !== modelConfig.Provider ||
      form.Model !== modelConfig.Model ||
      form.BaseURL !== modelConfig.BaseURL ||
      form.API !== modelConfig.API);

  const run = async (action: () => Promise<void>, done: string): Promise<void> => {
    setError(null);
    setMessage(null);
    try {
      await action();
      setMessage(done);
    } catch (cause) {
      setError(describeError(cause));
    }
  };

  const update = (patch: Partial<ModelConfig>): void => {
    setForm({ ...current, ...patch });
  };

  const field = (label: string, key: keyof ModelConfig, placeholder: string) => (
    <Field label={label} htmlFor={`model-${key}`}>
      <input
        id={`model-${key}`}
        value={current[key]}
        placeholder={placeholder}
        spellCheck={false}
        onChange={(event) => update({ [key]: event.target.value })}
        className={key === "Model" ? fieldClass : monoFieldClass}
      />
    </Field>
  );

  const submitConfig = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    const config: ModelConfig = {
      Provider: current.Provider.trim(),
      BaseURL: current.BaseURL.trim(),
      Model: current.Model.trim(),
      API: current.API,
    };
    void run(async () => {
      await saveModelConfig(config);
      setForm(null);
    }, "模型配置已保存，对之后的提问生效。");
  };

  const submitKey = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    const provider = providerInput.trim();
    void run(async () => {
      await saveProviderKey(provider, apiKey);
      setApiKey("");
    }, `已加密保存 ${provider} 的密钥。`);
  };

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-5 px-6 py-7">
        <PageHeader
          title="设置"
          description="配置主题外观、模型与供应商密钥。密钥由 Windows DPAPI 加密后保存在本机，绝不进入会话、数据库或日志。"
        />

        {message !== null && <Banner tone="ok">{message}</Banner>}
        {error !== null && <Banner tone="bad">{error}</Banner>}

        <SectionCard
          title="外观与光学方案"
          description="两套明暗方案（深空黑曜 / 白昼琉璃）即时生效并持久化；身份色随编码（冰青钴蓝）与审计（琥珀朱砂）自动流转。"
          actions={
            <div className="flex items-center gap-1 rounded-full bg-pill p-0.5 text-[11px]">
              {(
                [
                  { value: "dark", label: "深色", icon: Moon },
                  { value: "light", label: "浅色", icon: Sun },
                  { value: "system", label: "自动", icon: Monitor },
                ] as const
              ).map((opt) => {
                const Icon = opt.icon;
                const active = theme === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    aria-pressed={active}
                    onClick={() => setTheme(opt.value)}
                    className={join(
                      "relative inline-flex h-6 items-center gap-1 rounded-full px-2 transition-colors",
                      active ? "font-medium text-fg" : "text-fg-faint hover:text-fg",
                    )}
                  >
                    {active && (
                      <motion.span
                        layoutId="theme-seg-pill"
                        transition={{ type: "spring", stiffness: 520, damping: 38 }}
                        aria-hidden="true"
                        className="absolute inset-0 rounded-full bg-hover shadow-[var(--prism-specular)]"
                      />
                    )}
                    <span className="relative z-10 inline-flex items-center gap-1">
                      <Icon className="size-3" aria-hidden="true" />
                      {opt.label}
                    </span>
                  </button>
                );
              })}
            </div>
          }
        >
          <div className="grid gap-3 sm:grid-cols-2">
            {schemeCards.map((item) => {
              const meta = schemeMeta[item.key];
              const selected = resolvedTheme === item.key;
              return (
                <SpotlightCard key={item.key} className={join(selected && "ring-1 ring-accent-border")}>
                  <button
                    type="button"
                    aria-pressed={selected}
                    onClick={() => {
                      setTheme(item.key);
                      toast(`已切换到${meta.label}`);
                    }}
                    className="flex w-full items-center gap-3 p-3 text-left"
                  >
                    <span
                      className="flex h-12 w-16 shrink-0 overflow-hidden rounded-[8px] border"
                      style={{ borderColor: selected ? meta.ring : "var(--prism-border-default)" }}
                      aria-hidden="true"
                    >
                      <span className="h-full w-4" style={{ background: item.side }} />
                      <span className="relative flex-1" style={{ background: item.canvas }}>
                        <span className="absolute inset-x-1.5 top-1.5 h-1.5 rounded-full bg-[#5cc8ff]" />
                        <span className="absolute inset-x-1.5 bottom-1.5 h-1.5 rounded-full bg-[#ff9f43]" />
                      </span>
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="flex items-center gap-1.5 text-[13px] font-medium text-fg">
                        {meta.label}
                        {selected && <Check className="size-3.5 text-accent" aria-hidden="true" />}
                      </span>
                      <span className="block text-[11px] leading-snug text-fg-faint">{item.subtitle}</span>
                      <span className="mt-1 block text-[10.5px] text-fg-ghost">上：编码冰青 · 下：审计琥珀</span>
                    </span>
                  </button>
                </SpotlightCard>
              );
            })}
          </div>
        </SectionCard>

        <form onSubmit={submitConfig}>
          <SectionCard
            title="模型"
            description="编码与审计两个模式共用这一份配置。基址必须使用 HTTPS，或本机回环地址。"
            actions={
              <>
                {dirty && <span className="self-center text-xs text-warn">未保存</span>}
                <Button type="submit" size="small" variant={dirty ? "primary" : "secondary"}>
                  保存模型配置
                </Button>
              </>
            }
          >
            <div className="mb-3.5 flex flex-wrap items-center gap-1.5">
              <span className="mr-1 text-xs text-fg-subtle">常用供应商</span>
              {presets.map((preset) => (
                <Button
                  key={preset.Provider}
                  size="small"
                  onClick={() => update({ Provider: preset.Provider, BaseURL: preset.BaseURL, API: preset.API })}
                >
                  {preset.Provider}
                </Button>
              ))}
            </div>
            <div className="grid gap-3.5 sm:grid-cols-2">
              {field("供应商", "Provider", "例如 zhipu、openai")}
              {field("模型", "Model", "按供应商文档填写")}
              <div className="sm:col-span-2">{field("接口基址", "BaseURL", "https://…")}</div>
              <Field label="接口协议" htmlFor="model-API">
                <select
                  id="model-API"
                  value={current.API}
                  onChange={(event) => update({ API: event.target.value })}
                  className={fieldClass}
                >
                  {apiOptions.map((option) => (
                    <option key={option.value} value={option.value}>
                      {option.label}
                    </option>
                  ))}
                </select>
              </Field>
            </div>
          </SectionCard>
        </form>

        <form onSubmit={submitKey}>
          <SectionCard
            title="供应商密钥"
            description="保存后不再回显。已保存密钥的供应商列在下方。"
            actions={
              <Button type="submit" size="small" disabled={providerInput.trim() === "" || apiKey.trim() === ""}>
                <KeyRound className="size-3.5" aria-hidden="true" />
                保存密钥
              </Button>
            }
          >
            <div className="grid gap-3.5 sm:grid-cols-[12rem_minmax(0,1fr)]">
              <Field label="供应商" htmlFor="key-provider">
                <input
                  id="key-provider"
                  value={providerInput}
                  placeholder="与模型配置一致"
                  spellCheck={false}
                  onChange={(event) => setKeyProvider(event.target.value)}
                  className={monoFieldClass}
                />
              </Field>
              <Field label="API Key" htmlFor="key-value" hint="仅保存在本机系统加密库中。">
                <input
                  id="key-value"
                  type="password"
                  value={apiKey}
                  autoComplete="off"
                  spellCheck={false}
                  onChange={(event) => setApiKey(event.target.value)}
                  className={monoFieldClass}
                />
              </Field>
            </div>
            <div className="mt-3 flex flex-wrap items-center gap-1.5">
              {providers.length === 0 ? (
                <span className="text-xs text-fg-subtle">还没有保存任何密钥。</span>
              ) : (
                providers.map((provider) => (
                  <Metal key={provider} variant="button">
                    <Chip tone="ok">
                      <Check className="size-3" aria-hidden="true" />
                      {provider}
                    </Chip>
                  </Metal>
                ))
              )}
            </div>
          </SectionCard>
        </form>

        <SectionCard
          title="真实用量与护栏"
          description="已结算的模型调用（来自回环 ModelProxy）。内置步骤、成本与时长熔断；状态未知调用严禁自动重发。"
          actions={
            <Button size="small" onClick={() => void run(refreshUsage, "用量已刷新。")}>
              <RefreshCw className="size-3" aria-hidden="true" />
              刷新
            </Button>
          }
        >
          {usage.length === 0 ? (
            <p className="text-[13px] text-fg-subtle">还没有已结算的模型调用。</p>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[540px] border-collapse text-xs">
                <thead>
                  <tr className="border-b border-line text-left text-fg-subtle">
                    <th className="py-1.5 pr-3 font-medium">供应商</th>
                    <th className="py-1.5 pr-3 font-medium">模型</th>
                    <th className="py-1.5 px-2 text-right font-medium">调用</th>
                    <th className="py-1.5 px-2 text-right font-medium">输入 Token</th>
                    <th className="py-1.5 px-2 text-right font-medium">缓存命中</th>
                    <th className="py-1.5 px-2 text-right font-medium">输出 Token</th>
                    <th className="py-1.5 pl-2 text-right font-medium">估算费用（USD）</th>
                  </tr>
                </thead>
                <tbody className="num">
                  {usage.map((row) => (
                    <tr key={`${row.Provider}/${row.Model}`} className="border-b border-line last:border-b-0">
                      <td className="py-1.5 pr-3 font-sans">{row.Provider}</td>
                      <td className="py-1.5 pr-3">{row.Model}</td>
                      <td className="py-1.5 px-2 text-right">
                        <SlidingNumber value={row.Calls} format={formatCount} />
                      </td>
                      <td className="py-1.5 px-2 text-right">
                        <SlidingNumber value={row.InputTokens} format={formatCount} />
                      </td>
                      <td className="py-1.5 px-2 text-right">
                        <SlidingNumber value={row.CachedTokens} format={formatCount} />
                      </td>
                      <td className="py-1.5 px-2 text-right">
                        <SlidingNumber value={row.OutputTokens} format={formatCount} />
                      </td>
                      <td className="py-1.5 pl-2 text-right">
                        <SlidingNumber value={row.EstimatedUSD} format={(value) => value.toFixed(4)} />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </SectionCard>

        <SectionCard
          title="容器隔离与 Semgrep"
          description="所有终端、编译、单测、PoC、补丁判据与 Semgrep 均经 Go 校验授权并在 Docker / Podman 隔离容器执行；无容器时明确拒绝外部执行。"
          actions={
            <div className="flex items-center gap-1.5">
              <Button size="small" disabled={runtimeBusy} onClick={() => void refreshRuntime()}>
                <RefreshCw className="size-3" aria-hidden="true" />
                重新探测
              </Button>
              <Button size="small" variant="secondary" onClick={() => setTerminalOpen(true)}>
                <Terminal className="size-3" aria-hidden="true" />
                打开终端抽屉
              </Button>
            </div>
          }
        >
          <div className="space-y-3 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <Container className="size-4 text-accent" aria-hidden="true" />
              <Chip tone={runtime !== null && runtime.backend !== "none" ? "ok" : "warn"}>
                {runtime === null ? "探测中…" : runtime.backend === "none" ? "无可用容器（降级只读）" : `${runtime.backend} 可用`}
              </Chip>
              {runtime?.version && <span className="font-mono text-fg-subtle">{runtime.version}</span>}
              {runtime?.reason && <span className="text-warn">{runtime.reason}</span>}
            </div>
            {project !== null && (
              <div className="flex flex-wrap items-center gap-2">
                <input
                  className={join(monoFieldClass, "min-w-[220px] flex-1")}
                  value={semgrepRulePath}
                  onChange={(e) => setSemgrepRulePath(e.target.value)}
                  placeholder="本地 Semgrep 规则路径（例如 rules/security.yml）"
                  aria-label="本地 Semgrep 规则路径"
                />
                <Button size="small" variant="secondary" disabled={semgrepRulePath.trim() === ""} onClick={() => void runSemgrep()}>
                  容器运行 Semgrep
                </Button>
              </div>
            )}
          </div>
        </SectionCard>

        <SectionCard
          title="Skill 只读安全检查（SKILL.md）"
          description="导入的 SKILL.md 默认只读，严禁自动加载项目目录内的可执行扩展；可在此预检风险。"
          actions={
            <Button size="small" disabled={skillPath.trim() === ""} onClick={() => void inspectSkill()}>
              <ShieldCheck className="size-3" aria-hidden="true" />
              校验 Skill
            </Button>
          }
        >
          <div className="space-y-2 text-xs">
            <input
              className={monoFieldClass}
              value={skillPath}
              onChange={(e) => setSkillPath(e.target.value)}
              placeholder="输入 SKILL.md 文件路径"
              aria-label="SKILL.md 路径"
            />
            {skillError !== null && <p role="alert" className="text-bad">{skillError}</p>}
            {skillResult !== null && (
              <div className="space-y-1 rounded-[10px] border border-line bg-pill/50 p-3">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-medium text-fg">{skillResult.name || "未命名 Skill"}</span>
                  <Chip tone={skillResult.has_scripts ? "warn" : "ok"}>
                    {skillResult.has_scripts ? `含脚本引用（${(skillResult.script_files ?? []).length} 个，需受控隔离）` : "纯只读说明"}
                  </Chip>
                  <Chip tone="neutral">只读={skillResult.read_only ? "是" : "否"}</Chip>
                </div>
                <p className="font-mono text-[10.5px] text-fg-ghost">{skillResult.path}</p>
                {(skillResult.script_files ?? []).length > 0 && (
                  <p className="font-mono text-[10.5px] text-warn">
                    检测到脚本：{(skillResult.script_files ?? []).join(", ")}
                  </p>
                )}
              </div>
            )}
          </div>
        </SectionCard>

        <SectionCard
          title="项目交付门禁与知识库"
          description="设置当前项目的 Git 交付三档轻量门禁策略，并可直达编码工作台管理 L2–L4 知识库与大扫除。"
          actions={
            <Button size="small" variant="secondary" onClick={() => setNav("coding")}>
              前往编码工作台
            </Button>
          }
        >
          {project === null ? (
            <p className="text-xs text-fg-subtle">打开项目后可切换该项目对应的交付门禁档位（personal / team / strict）。</p>
          ) : (
            <div className="space-y-2.5 text-xs">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-fg-subtle">当前项目：{project.Name}</span>
                <Chip tone="accent">{gatePreset}</Chip>
              </div>
              <div className="grid gap-2 sm:grid-cols-3">
                {(
                  [
                    { key: "personal", title: "personal · 个人轻量", desc: "提醒风险但不强阻断，支持具名确认继续" },
                    { key: "team", title: "team · 团队协同", desc: "拦截高危未解决漏洞，允许一次性具名豁免" },
                    { key: "strict", title: "strict · 严格发布", desc: "强制拦截未覆盖高风险文件与漏洞，禁止豁免" },
                  ] as const
                ).map((item) => (
                  <button
                    key={item.key}
                    type="button"
                    aria-pressed={gatePreset === item.key}
                    onClick={() => void saveGatePreset(item.key)}
                    className={join(
                      "rounded-[10px] border p-2.5 text-left transition-colors",
                      gatePreset === item.key
                        ? "border-accent-border bg-accent-soft/40 text-fg"
                        : "border-line bg-pill/40 text-fg-subtle hover:bg-hover",
                    )}
                  >
                    <div className="font-medium text-fg">{item.title}</div>
                    <div className="mt-0.5 text-[11px] text-fg-ghost">{item.desc}</div>
                  </button>
                ))}
              </div>
            </div>
          )}
        </SectionCard>
      </div>
    </div>
  );
}
