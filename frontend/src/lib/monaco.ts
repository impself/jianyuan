import * as monaco from "monaco-editor";
import EditorWorker from "monaco-editor/editor/editor.worker?worker";

let initialized = false;

/** 初始化本地打包的 Monaco 同源 Web Worker，彻底避免外网请求并适配严格离线 CSP。 */
export function ensureMonacoLocal(): typeof monaco {
  if (!initialized) {
    initialized = true;
    globalThis.MonacoEnvironment = {
      getWorker() {
        return new EditorWorker();
      },
    };
  }
  return monaco;
}
