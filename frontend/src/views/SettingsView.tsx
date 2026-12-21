import { useState } from "react";
import type { FormEvent } from "react";
import { motion } from "framer-motion";
import { Check, KeyRound, Monitor, Moon, RefreshCw, Sun } from "lucide-react";
import { toast } from "sonner";

import type { ModelConfig } from "../../bindings/yuanjian/internal/app";
import { Banner, Button, Chip, Field, PageHeader, SectionCard, fieldClass, join, monoFieldClass } from "../components/ui";
import { describeError } from "../lib/errors";
import type { PaletteKey } from "../stores/useLayoutStore";
import { paletteMeta, useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

const defaultAPI = "anthropic-messages";

const apiOptions = [
  { value: "openai-completions", label: "OpenAI Chat Completions" },
  { value: "anthropic-messages", label: "Anthropic Messages" },
];

const presets: readonly ModelConfig[] = [
  { Provider: "zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "", API: "openai-completions" },
  { Provider: "openai", BaseURL: "https://api.openai.com/v1", Model: "", API: "openai-completions" },
  { Provider: "anthropic", BaseURL: "https://api.anthropic.com", Model: "", API: "anthropic-messages" },
];

const paletteCards: readonly { key: PaletteKey; subtitle: string; side: string }[] = [
  { key: "obsidian", subtitle: "冷调深灰 · 钴蓝微光", side: "#09090b" },
  { key: "warm", subtitle: "低蓝光暖炭 · 琥珀柔光", side: "#100f0d" },
  { key: "crystal", subtitle: "浅灰蓝侧栏 · 通透冷晶", side: "#e8eef6" },
  { key: "alabaster", subtitle: "暖白纸感 · 赤陶温润", side: "#ebe6dc" },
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
  const palette = useLayoutStore((store) => store.palette);
  const setPalette = useLayoutStore((store) => store.setPalette);
  const theme = useLayoutStore((store) => store.theme);
  const setTheme = useLayoutStore((store) => store.setTheme);

  const [form, setForm] = useState<ModelConfig | null>(null);
  const [keyProvider, setKeyProvider] = useState<string | null>(null);
  const [apiKey, setApiKey] = useState("");
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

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
          title="外观与光学色板"
          description="四套经典双态色板（深空黑曜 / 暖炭玄岩 / 白昼冷晶 / 暖白画册），即时生效并自动持久化。"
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
          <div className="grid gap-2.5 sm:grid-cols-2">
            {paletteCards.map((item) => {
              const meta = paletteMeta[item.key];
              const selected = palette === item.key;
              return (
                <button
                  key={item.key}
                  type="button"
                  aria-pressed={selected}
                  onClick={() => {
                    setPalette(item.key);
                    toast(`已切换到${meta.label}`);
                  }}
                  className={join(
                    "flex items-center gap-3 rounded-[10px] border p-2.5 text-left transition-all",
                    selected
                      ? "border-accent-border bg-accent-soft shadow-[var(--prism-specular)]"
                      : "border-line bg-pill/60 hover:border-line-strong hover:bg-hover",
                  )}
                >
                  <span
                    className="flex h-10 w-14 shrink-0 overflow-hidden rounded-[7px] border"
                    style={{ borderColor: selected ? meta.ring : "var(--prism-border-default)" }}
                    aria-hidden="true"
                  >
                    <span className="h-full w-4" style={{ background: item.side }} />
                    <span className="relative flex-1" style={{ background: meta.swatch }}>
                      <span
                        className="absolute inset-x-1.5 bottom-1.5 h-1.5 rounded-full"
                        style={{ background: meta.ring }}
                      />
                    </span>
                  </span>
                  <span className="min-w-0 flex-1">
                    <span className="flex items-center gap-1.5 text-[13px] font-medium text-fg">
                      {meta.label}
                      {selected && <Check className="size-3.5 text-accent" aria-hidden="true" />}
                    </span>
                    <span className="block truncate text-[11px] text-fg-faint">{item.subtitle}</span>
                  </span>
                </button>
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
                  <Chip key={provider} tone="ok">
                    <Check className="size-3" aria-hidden="true" />
                    {provider}
                  </Chip>
                ))
              )}
            </div>
          </SectionCard>
        </form>

        <SectionCard
          title="真实用量"
          description="已结算的模型调用（来自回环 ModelProxy）。上限熔断等护栏将在阶段 3 接入。"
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
                      <td className="py-1.5 px-2 text-right">{formatCount(row.Calls)}</td>
                      <td className="py-1.5 px-2 text-right">{formatCount(row.InputTokens)}</td>
                      <td className="py-1.5 px-2 text-right">{formatCount(row.CachedTokens)}</td>
                      <td className="py-1.5 px-2 text-right">{formatCount(row.OutputTokens)}</td>
                      <td className="py-1.5 pl-2 text-right">{row.EstimatedUSD.toFixed(4)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </SectionCard>

        <SectionCard title="后续接入" description="这些设置项随对应阶段交付，当前不展示为可操作控件。">
          <ul className="grid gap-1.5 text-xs text-fg-subtle sm:grid-cols-2">
            <li>容器隔离检测（Docker / Podman） · 阶段 2</li>
            <li>Skills 与 MCP 管理 · 阶段 2</li>
            <li>L1–L4 知识库与门禁档位 · 阶段 3</li>
            <li>轻量用量上限与熔断 · 阶段 3</li>
          </ul>
        </SectionCard>
      </div>
    </div>
  );
}
