import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

test("立即退出后，两个会话的草稿分别恢复，旧保存结果不删除新草稿", (t) => {
  const dir = mkdtempSync(fileURLToPath(new URL("../node_modules/.draft-check-", import.meta.url)));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const moduleURL = new URL("../src/lib/draftJournal.ts", import.meta.url).href;
  const run = (code: string): string => {
    const result = spawnSync(process.execPath, [
      "--experimental-webstorage", `--localstorage-file=${join(dir, "drafts")}`, "--input-type=module", "--eval",
      `import { draftJournal } from ${JSON.stringify(moduleURL)};\n${code}`,
    ], { encoding: "utf8", timeout: 5_000 });
    assert.equal(result.status, 0, result.error?.message ?? result.stderr);
    return result.stdout.trim();
  };
  run(`
    draftJournal.stage("coding-session", "编码草稿");
    draftJournal.stage("audit-session", "以前的审计草稿");
    draftJournal.stage("audit-session", "最新审计草稿");
    draftJournal.acknowledge("audit-session", "以前的审计草稿");
  `);
  assert.equal(run(`
    console.log(JSON.stringify([draftJournal.read("coding-session"), draftJournal.read("audit-session")]));
    draftJournal.acknowledge("coding-session", "编码草稿");
    draftJournal.stage("audit-session", "");
  `), JSON.stringify(["编码草稿", "最新审计草稿"]));
  assert.equal(run(`
    console.log(JSON.stringify([draftJournal.read("coding-session"), draftJournal.read("audit-session")]));
  `), JSON.stringify([null, ""]));
});
