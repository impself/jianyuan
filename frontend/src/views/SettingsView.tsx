import { useState } from "react";
import type { FormEvent } from "react";
import { Check, KeyRound, RefreshCw } from "lucide-react";

import type { ModelConfig } from "../../bindings/yuanjian/internal/app";
import { describeError } from "../lib/errors";
import { Banner, Button, Chip, Field, PageHeader, SectionCard, fieldClass, monoFieldClass } from "../components/ui";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

const defaultAPI = "anthropic-messages";

const apiOptions = [
  { value: "openai-completions", label: "OpenAI Chat Completions" },
  { value: "anthropic-messages", label: "Anthropic Messages" },
];

/** 供应商预设只填供应商名、基址与协议；模型名变化快，留给用户按供应商文档填写。 */
const presets: readonly ModelConfig[] = [
  { Provider: "zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "", API: "openai-completions" },
  { Provider: "openai", BaseURL: "https://api.openai.com/v1", Model: "", API: "openai-completions" },
  { Provider: "anthropic", BaseURL: "https://api.anthropic.com", Model: "", API: "anthropic-messages" },
];

function withDefaultAPI(config: ModelConfig): ModelConfig {
  return config.API === "" ? { ...config, API: defaultAPI } : config;
}

function formatCount(value: number): string {
  return value.toLocaleString("zh-CN");
}

/** SettingsView 配置供应商与模型、把 API Key 交给系统加密保存，并展示轻量用量。 */
export function SettingsView() {
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const providers = useWorkspaceStore((store) => store.providers);
  const usage = useWorkspaceStore((store) => store.usage);
  const saveModelConfig = useWorkspaceStore((store) => store.saveModelConfig);
  const saveProviderKey = useWorkspaceStore((store) => store.saveProviderKey);
  const refreshUsage = useWorkspaceStore((store) => store.refreshUsage);
  // 表单里只存用户的修改；没改过时直接显示已保存的配置，免得启动时配置还没读回来就被定格成空值。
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
    // 粘贴来的值常带首尾空格：供应商名要与密钥库里的名字逐字对上，所以先去掉再保存。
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
      <div className="mx-auto flex max-w-3xl flex-col gap-6 px-8 py-8">
        <PageHeader title="设置" description="配置模型与供应商密钥。密钥由 Windows DPAPI 加密后保存在本机，不会进入会话、数据库或日志。" />

        {message !== null && <Banner tone="ok">{message}</Banner>}
        {error !== null && <Banner tone="bad">{error}</Banner>}

        <form onSubmit={submitConfig}>
          <SectionCard
            title="模型"
            description="编码与审计两个模式共用这一份配置。基址必须使用 HTTPS，或本机回环地址。"
            actions={
              <>
                {dirty && <span className="self-center text-xs text-brass-300">有未保存的更改</span>}
                <Button type="submit" variant={dirty ? "primary" : "secondary"}>保存模型配置</Button>
              </>
            }
          >
            <div className="mb-4 flex flex-wrap items-center gap-2">
              <span className="text-xs text-paper-500">常用供应商</span>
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
            <div className="grid gap-4 sm:grid-cols-2">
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
            description="保存后不再回显。已保存密钥的供应商会列在下面。"
            actions={
              <Button type="submit" disabled={providerInput.trim() === "" || apiKey.trim() === ""}>
                <KeyRound className="size-3.5" />
                保存密钥
              </Button>
            }
          >
            <div className="grid gap-4 sm:grid-cols-[12rem_minmax(0,1fr)]">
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
              <Field label="API Key" htmlFor="key-value" hint="只保存在本机的系统加密库里。">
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
            <div className="mt-4 flex flex-wrap items-center gap-2">
              {providers.length === 0 ? (
                <span className="text-xs text-paper-500">还没有保存任何密钥。</span>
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
          title="用量"
          description="已结算的模型调用。上限熔断等护栏在阶段 3 接入。"
          actions={
            <Button
              onClick={() =>
                void run(refreshUsage, "用量已刷新。")
              }
            >
              <RefreshCw className="size-3.5" />
              刷新
            </Button>
          }
        >
          {usage.length === 0 ? (
            <p className="text-[13px] text-paper-500">还没有已结算的模型调用。</p>
          ) : (
            <table className="w-full border-collapse text-xs">
              <thead>
                <tr className="border-b border-ink-700 text-left text-paper-500">
                  <th className="py-1.5 font-medium">供应商</th>
                  <th className="py-1.5 font-medium">模型</th>
                  <th className="py-1.5 text-right font-medium">调用</th>
                  <th className="py-1.5 text-right font-medium">输入 Token</th>
                  <th className="py-1.5 text-right font-medium">缓存命中</th>
                  <th className="py-1.5 text-right font-medium">输出 Token</th>
                  <th className="py-1.5 text-right font-medium">估算费用（USD）</th>
                </tr>
              </thead>
              <tbody className="tabular-nums">
                {usage.map((row) => (
                  <tr key={`${row.Provider}/${row.Model}`} className="border-b border-ink-800 last:border-b-0">
                    <td className="py-1.5">{row.Provider}</td>
                    <td className="py-1.5">{row.Model}</td>
                    <td className="py-1.5 text-right">{formatCount(row.Calls)}</td>
                    <td className="py-1.5 text-right">{formatCount(row.InputTokens)}</td>
                    <td className="py-1.5 text-right">{formatCount(row.CachedTokens)}</td>
                    <td className="py-1.5 text-right">{formatCount(row.OutputTokens)}</td>
                    <td className="py-1.5 text-right">{row.EstimatedUSD.toFixed(4)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </SectionCard>

        <SectionCard title="后续接入" description="这些设置项随对应阶段一起交付，现在不显示为可操作的控件。">
          <ul className="grid gap-2 text-xs text-paper-500 sm:grid-cols-2">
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
