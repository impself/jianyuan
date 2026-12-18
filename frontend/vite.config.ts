import { mkdirSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { join } from "node:path";
import { defineConfig } from "vite";
import type { Plugin } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import wails from "@wailsio/runtime/plugins/vite";

const distDir = fileURLToPath(new URL("./dist", import.meta.url));

/** keepDistPlaceholder 在每次构建后补回 frontend/dist/.gitkeep：清空输出目录会把它删掉，
 * 而 Go 的 embed 需要目录里至少有一个文件，才能在没有前端产物时编译通过。 */
const keepDistPlaceholder: Plugin = {
  name: "yuanjian-keep-dist-placeholder",
  apply: "build",
  writeBundle() {
    mkdirSync(distDir, { recursive: true });
    writeFileSync(join(distDir, ".gitkeep"), "");
  },
};

/**
 * csp 只在正式构建里给页面加内容安全策略。开发服务器要注入热更新脚本，不能带它。
 * 事件流走本机回环端口，所以 connect-src 额外放行 127.0.0.1。
 */
const csp: Plugin = {
  name: "yuanjian-csp",
  apply: "build",
  transformIndexHtml: () => [
    {
      tag: "meta",
      attrs: {
        "http-equiv": "Content-Security-Policy",
        content:
          "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; " +
          "connect-src 'self' http://127.0.0.1:*; base-uri 'none'; form-action 'none'",
      },
      injectTo: "head",
    },
  ],
};

export default defineConfig({
  server: { host: "127.0.0.1", port: 9245, strictPort: true },
  plugins: [react(), tailwindcss(), wails("./bindings"), csp, keepDistPlaceholder],
  // WebView2 原生支持 modulepreload；关掉 Vite 的内联垫片，页面才能带上严格的内容安全策略。
  build: { modulePreload: { polyfill: false } },
});
