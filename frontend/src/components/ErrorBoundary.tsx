import { Component } from "react";
import type { ErrorInfo, ReactNode } from "react";

interface Props {
  children: ReactNode;
}

interface State {
  message: string;
}

/** ErrorBoundary 兜住渲染期异常，界面给出可读原因而不是整屏空白。 */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { message: "" };

  static getDerivedStateFromError(error: unknown): State {
    return { message: error instanceof Error ? error.message : String(error) };
  }

  componentDidCatch(error: unknown, info: ErrorInfo): void {
    console.error("yuanjian: 界面渲染失败", error, info.componentStack);
  }

  render(): ReactNode {
    if (this.state.message === "") {
      return this.props.children;
    }
    return (
      <div className="flex h-full flex-col items-start gap-3 bg-ink-950 p-8 text-paper-50">
        <span
          className="flex size-10 items-center justify-center rounded-[5px] bg-cinnabar-500 text-lg leading-none font-bold"
          aria-hidden="true"
        >
          鉴
        </span>
        <h1 className="text-lg font-light">界面出错了</h1>
        <p className="max-w-xl text-[13px] text-paper-300">
          关闭后重新打开应用即可恢复；已保存的项目、草稿与对话不会丢失。下面的信息可以截图反馈给开发者。
        </p>
        <pre className="max-w-full overflow-auto rounded-md border border-ink-700 bg-ink-900 p-3 font-mono text-xs text-paper-300">
          {this.state.message}
        </pre>
      </div>
    );
  }
}
