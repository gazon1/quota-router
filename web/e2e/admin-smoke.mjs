import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { chromium } from "playwright";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const token = "operator-secret";

function startServer() {
  const child = spawn("go", ["run", "./web/e2e/server"], {
    cwd: repoRoot,
    env: { ...process.env, ADMIN_TOKEN: token },
    stdio: ["ignore", "pipe", "inherit"],
    // Put go run and the compiled server in one process group so cleanup
    // stops both; otherwise go run exits first and orphans its child.
    detached: true,
  });
  const url = new Promise((resolve, reject) => {
    let buffer = "";
    const timer = setTimeout(() => reject(new Error("timed out waiting for the UI server")), 60_000);
    child.stdout.setEncoding("utf8");
    child.stdout.on("data", (chunk) => {
      buffer += chunk;
      const line = buffer.split("\n").find((entry) => entry.startsWith("LISTEN "));
      if (line) {
        clearTimeout(timer);
        resolve(line.slice("LISTEN ".length).trim());
      }
    });
    child.once("exit", (code, signal) => {
      clearTimeout(timer);
      reject(new Error(`UI server exited before listening (code=${code}, signal=${signal})`));
    });
  });
  return { child, url };
}

async function revisionCell(page, label) {
  const text = await page.locator("tr").filter({ hasText: label }).locator("td").nth(1).textContent();
  return text?.trim();
}

const { child, url } = startServer();
let browser;
try {
  browser = await chromium.launch();
  const page = await browser.newPage();

  await page.goto(await url);
  await page.getByText("Operator authentication").waitFor({ timeout: 15_000 });
  await page.getByLabel("Operator token").fill(token);
  await page.getByRole("button", { name: "Use token" }).click();

  await page.getByText("Effective configuration").waitFor({ timeout: 15_000 });
  assert.equal(await revisionCell(page, "Desired revision"), "0");

  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "Disable" }).waitFor();
  await page.getByRole("link", { name: "Models" }).click();
  await page.getByText("m", { exact: true }).first().waitFor();

  await page.getByRole("link", { name: "Providers" }).click();
  const disable = page.getByRole("button", { name: "Disable" });
  await disable.waitFor();
  page.once("dialog", (dialog) => dialog.accept());
  const [response] = await Promise.all([
    page.waitForResponse(
      (candidate) =>
        candidate.request().method() === "PATCH" &&
        candidate.url().endsWith("/v1/admin/providers/p"),
    ),
    disable.click(),
  ]);
  assert.equal(response.status(), 200);
  const mutation = await response.json();
  assert.equal(mutation.desired_revision, 1);
  assert.equal(mutation.active_revision, 0);
  assert.equal(mutation.restart_required, true);
  assert.equal(mutation.crash_durability_confirmed, true);
  assert.equal(mutation.config.providers.p.enabled, false);

  await page.getByRole("link", { name: "Dashboard" }).click();
  await page.getByText("restart required").waitFor({ timeout: 15_000 });
  assert.equal(await revisionCell(page, "Desired revision"), "1");
  assert.equal(await revisionCell(page, "Active revision"), "0");
  assert.equal(await revisionCell(page, "Crash durability confirmed"), "true");

  await page.reload();
  await page.getByText("Operator authentication").waitFor({ timeout: 15_000 });
  assert.equal(await page.getByLabel("Operator token").inputValue(), "");

  console.log("admin UI smoke test passed");
} finally {
  if (browser) await browser.close();
  if (child.exitCode === null) {
    try {
      process.kill(-child.pid, "SIGTERM");
    } catch {
      // The process group already exited.
    }
  }
  await Promise.race([once(child, "exit"), new Promise((resolve) => setTimeout(resolve, 3_000))]);
  if (child.exitCode === null) {
    try {
      process.kill(-child.pid, "SIGKILL");
    } catch {
      // The process group already exited.
    }
  }
  child.stdout?.destroy();
}
