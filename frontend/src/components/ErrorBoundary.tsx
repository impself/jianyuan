import { Component } from "react";
import type { ErrorInfo, ReactNode } from "react";
import { RotateCcw } from "lucide-react";

import { Button } from "./ui";

interface Props {
  children: ReactNode;
  scope?: string;
  compact?: boolean;
}

interface State {
  message: string;
}

/** ErrorBoundary 兜住渲染期异常，提供可读诊断与一键重试入口，避免整屏空白或裸露报错。 */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { message: "" };

  static getDerivedStateFromError(error: unknown): State {
    return { message: error instanceof Error ? error.message : String(error) };
  }

  componentDidCatch(error: unknown, info: ErrorInfo): void {
    console.error(`yuanjian: ${this.props.scope ?? "界面"}渲染失败`, error, info.componentStack);
  }

  private reset = (): void => {
    this.setState({ message: "" });
  };

  render(): ReactNode {
    if (this.state.message === "") {
      return this.props.children;
    }
    if (this.props.compact) {
      return (
        <div role="alert" className="flex h-full flex-col items-start justify-center gap-2.5 bg-base p-4 text-fg">
          <p className="text-[13px] font-medium">{this.props.scope ?? "当前模块"}渲染异常</p>
          <pre className="max-h-32 max-w-full overflow-auto rounded-[5px] border border-line bg-card px-2.5 py-1.5 font-mono text-[11px] text-fg-subtle">
            {this.state.message}
          </pre>
          <Button size="small" variant="secondary" onClick={this.reset}>
            <RotateCcw className="size-3" aria-hidden="true" />
            重试渲染
          </Button>
        </div>
      );
    }
    return (
      <div role="alert" className="flex h-full flex-col items-start justify-center gap-3 bg-base p-8 text-fg">
        <span
          className="flex size-9 items-center justify-center rounded-[5px] bg-accent text-base leading-none font-bold text-accent-fg"
          aria-hidden="true"
        >
          鉴
        </span>
        <h1 className="text-base font-semibold">界面出错了</h1>
        <p className="max-w-xl text-[13px] text-fg-subtle">
          已保存的项目、草稿与对话记录不受影响。可以尝试重新渲染当前视图，或重新启动应用。
        </p>
        <pre className="max-w-full overflow-auto rounded-[5px] border border-line bg-card p-3 font-mono text-xs text-fg-subtle">
          {this.state.message}
        </pre>
        <div className="flex items-center gap-2">
          <Button variant="primary" size="small" onClick={this.reset}>
            <RotateCcw className="size-3.5" aria-hidden="true" />
            重试恢复
          </Button>
          <Button variant="secondary" size="small" onClick={() => window.location.reload()}>
            刷新界面
          </Button>
        </div>
      </div>
    );
  }
}
