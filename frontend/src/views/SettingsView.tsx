import { useState } from "react";
import type { FormEvent } from "react";
import { motion } from "framer-motion";
import { Check, KeyRound, Monitor, Moon, RefreshCw, Sun } from "lucide-react";
import { toast } from "sonner";

import type { ModelConfig } from "../../bindings/yuanjian/internal/app";
import { Banner, Button, Chip, Field, PageHeader, SectionCard, fieldClass, join, monoFieldClass } from "../components/ui";
import { describeError } from "../lib/errors";
import { Metal } from "../fx/Metal";
import { SlidingNumber } from "../fx/SlidingNumber";
import { SpotlightCard } from "../fx/SpotlightCard";
import { schemeMeta, useLayoutStore } from "../stores/useLayoutStore";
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
