import type { ModelConfig } from "../../bindings/yuanjian/internal/app";

export const defaultModelAPI = "anthropic-messages";

export const modelAPIOptions = [
  { value: "openai-completions", label: "OpenAI Chat Completions" },
  { value: "anthropic-messages", label: "Anthropic Messages" },
] as const;

export const modelPresets: readonly ModelConfig[] = [
  { Provider: "zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "", API: "openai-completions" },
  { Provider: "openai", BaseURL: "https://api.openai.com/v1", Model: "", API: "openai-completions" },
  { Provider: "anthropic", BaseURL: "https://api.anthropic.com", Model: "", API: "anthropic-messages" },
];
