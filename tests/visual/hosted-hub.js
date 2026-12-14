// Starts a real hosted hub for the browser, by running the Go preview test.
//
// `TestHostedBrowserPreview` in `internal/hubserver/hosted_browser_preview_test.go`
// (build tag `detent_hostedpreview`, so plain `go test` never runs it)
// opens a hosted hub with the conversation product enabled and a fake WorkOS
// provider on an ephemeral port, writes a JSON fixture describing it, and then
// holds the process open for five minutes or until `POST <stop>`. That test is
// the only thing in this repository that serves the real `/chat` surface with
// real sessions, real authorization and real durable history, so the
// conversation spec drives it rather than a mock.
const fs = require("node:fs");
const path = require("node:path");
const { spawn } = require("node:child_process");

const FIXTURE_LINE = /Hosted browser fixture:\s+(\S+)/;
const CONTROLLER_LINE = /Hosted browser controller:\s+(\S+)/;
const STARTUP_TIMEOUT_MS = 180_000;
const STOP_REQUEST_TIMEOUT_MS = 5_000;
const EXIT_TIMEOUT_MS = 15_000;

function hasExited(child) {
  return child.exitCode !== null || child.signalCode !== null;
}

function waitForExit(child, timeoutMs) {
  return new Promise((resolve) => {
    if (hasExited(child)) {
      resolve();
      return;
    }
    const timeout = setTimeout(() => {
      if (!hasExited(child)) child.kill("SIGKILL");
      resolve();
    }, timeoutMs);
    child.once("exit", () => {
      clearTimeout(timeout);
      resolve();
    });
  });
}

async function terminate(child) {
  if (hasExited(child)) return;
  const exited = waitForExit(child, EXIT_TIMEOUT_MS);
  child.kill("SIGTERM");
  await exited;
}

function validateFixture(fixture) {
  for (const key of [
    "url",
    "chat",
    "stop",
    "conversation",
    "work_item",
    "project_id",
    "owner_email",
  ]) {
    if (typeof fixture[key] !== "string" || fixture[key].length === 0) {
      throw new Error(`The hosted hub fixture is missing ${key}: ${JSON.stringify(fixture)}`);
    }
  }
  // The spec signs in as more than one account, so the accounts it names have
  // to be there: a missing one would otherwise read as a navigation failure.
  for (const account of ["owner", "viewer"]) {
    if (typeof fixture.accounts?.[account] !== "string") {
      throw new Error(
        `The hosted hub fixture has no ${account} account: ${JSON.stringify(fixture.accounts)}`,
      );
    }
  }
}

function spawnPreviewProcess(env) {
  return spawn(
    process.env.DETENT_HOSTED_PREVIEW_BINARY || "go",
    process.env.DETENT_HOSTED_PREVIEW_BINARY
      ? ["-test.run=^TestHostedBrowserPreview$", "-test.v", "-test.timeout=25m"]
      : [
          "test",
          "-tags=detent_hostedpreview",
          "-p",
          "4",
          "./internal/hubserver",
          "-run",
          "^TestHostedBrowserPreview$",
          "-count=1",
          "-v",
          "-timeout",
          "25m",
        ],
    {
      cwd: process.cwd(),
      env: { ...process.env, NO_COLOR: "1", ...env },
      stdio: ["ignore", "pipe", "pipe"],
    },
  );
}

async function startHostedHubController() {
  const scratch = process.env.TMPDIR || process.env.TMP || process.env.TEMP;
  if (!scratch) throw new Error("The hosted preview requires a scratch directory");
  const evidenceDir = path.join(scratch, "playwright-evidence", "hosted-hub-controller");
  fs.mkdirSync(evidenceDir, { recursive: true });
  const logPath = path.join(evidenceDir, "hosted-hub-controller.log");
  fs.writeFileSync(logPath, "");

  const child = spawnPreviewProcess({ DETENT_HOSTED_PREVIEW_CONTROL: "1" });
  let output = "";
  const ready = new Promise((resolve, reject) => {
    const timeout = setTimeout(() => {
      reject(new Error(`Timed out waiting for the hosted hub controller.\n${output}`));
    }, STARTUP_TIMEOUT_MS);

    function handleData(chunk) {
      const text = chunk.toString();
      output += text;
      fs.appendFileSync(logPath, text);
      const match = output.match(CONTROLLER_LINE);
      if (match) {
        clearTimeout(timeout);
        resolve(match[1]);
      }
    }

    child.stdout.on("data", handleData);
    child.stderr.on("data", handleData);
    child.once("error", (error) => {
      clearTimeout(timeout);
      reject(error);
    });
    child.once("exit", (code, signal) => {
      clearTimeout(timeout);
      reject(
        new Error(
          `The hosted hub controller exited before it was ready: code=${code} signal=${signal}\n${output}`,
        ),
      );
    });
  });

  let controllerPath;
  try {
    controllerPath = await ready;
  } catch (error) {
    await terminate(child);
    throw error;
  }

  const controller = JSON.parse(fs.readFileSync(controllerPath, "utf8"));
  let stopped = false;
  return {
    url: controller.url,
    logPath,
    output() {
      return output;
    },
    async stop() {
      if (stopped) return;
      stopped = true;
      const exited = waitForExit(child, EXIT_TIMEOUT_MS);
      await fetch(controller.stop, {
        method: "POST",
        signal: AbortSignal.timeout(STOP_REQUEST_TIMEOUT_MS),
      }).catch(() => {});
      await exited;
    },
  };
}

/**
 * Runs the Go preview test and resolves once its fixture file is readable.
 *
 * @returns {Promise<{fixture: object, output: () => string, stop: () => Promise<void>}>}
 */
async function startHostedHub(name = "conversation", options = {}) {
  const controllerURL = process.env.DETENT_HOSTED_PREVIEW_CONTROLLER;
  if (controllerURL) {
    const response = await fetch(`${controllerURL}/instances`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, env: options.env || {} }),
      signal: AbortSignal.timeout(STARTUP_TIMEOUT_MS),
    });
    if (!response.ok) {
      const detail = await response.text().catch(() => "");
      throw new Error(`Hosted hub controller failed (${response.status}): ${detail}`);
    }
    const fixture = await response.json();
    validateFixture(fixture);
    const logPath = process.env.DETENT_HOSTED_PREVIEW_CONTROLLER_LOG || "";
    let stopped = false;
    return {
      fixture,
      logPath,
      output() {
        return logPath && fs.existsSync(logPath) ? fs.readFileSync(logPath, "utf8") : "";
      },
      async stop() {
        if (stopped) return;
        stopped = true;
        await fetch(fixture.stop, {
          method: "POST",
          signal: AbortSignal.timeout(STOP_REQUEST_TIMEOUT_MS),
        }).catch(() => {});
      },
    };
  }

  const scratch = process.env.TMPDIR || process.env.TMP || process.env.TEMP;
  if (!scratch) throw new Error("The hosted preview requires a scratch directory");
  const evidenceDir = path.join(scratch, "playwright-evidence", `${name}-worker-${process.env.TEST_WORKER_INDEX ?? 0}`);
  fs.mkdirSync(evidenceDir, { recursive: true });
  const logPath = path.join(evidenceDir, "hosted-hub.log");
  fs.writeFileSync(logPath, "");

  const child = spawnPreviewProcess(options.env);

  let output = "";
  const ready = new Promise((resolve, reject) => {
    const timeout = setTimeout(() => {
      reject(new Error(`Timed out waiting for the hosted hub fixture.\n${output}`));
    }, STARTUP_TIMEOUT_MS);

    function handleData(chunk) {
      const text = chunk.toString();
      output += text;
      fs.appendFileSync(logPath, text);
      const match = output.match(FIXTURE_LINE);
      if (match) {
        clearTimeout(timeout);
        resolve(match[1]);
      }
    }

    child.stdout.on("data", handleData);
    child.stderr.on("data", handleData);
    child.once("error", (error) => {
      clearTimeout(timeout);
      reject(error);
    });
    child.once("exit", (code, signal) => {
      clearTimeout(timeout);
      reject(
        new Error(
          `The hosted hub preview exited before it was ready: code=${code} signal=${signal}\n${output}`,
        ),
      );
    });
  });
  let fixturePath;
  try {
    fixturePath = await ready;
  } catch (error) {
    await terminate(child);
    throw error;
  }

  const fixture = JSON.parse(fs.readFileSync(fixturePath, "utf8"));
  validateFixture(fixture);

  let stopped = false;
  return {
    fixture,
    logPath,
    output() {
      return output;
    },
    async stop() {
      if (stopped) return;
      stopped = true;
      // The preview test returns from its own handler, so the Go process ends
      // on its own and the temporary database is cleaned up by `t.Cleanup`.
      const exited = waitForExit(child, EXIT_TIMEOUT_MS);
      await fetch(fixture.stop, {
        method: "POST",
        signal: AbortSignal.timeout(STOP_REQUEST_TIMEOUT_MS),
      }).catch(() => {});
      await exited;
    },
  };
}

async function resetSavedWorkViews(page) {
  const statuses = await page.evaluate(async () => {
    const bootstrap = await (await fetch("/chat/bootstrap")).json();
    const scopes = [bootstrap.api_base, ...bootstrap.projects.map((project) => `${bootstrap.api_base}/projects/${project.id}`)];
    return Promise.all(scopes.map(async (scope) => (await fetch(`${scope}/work-view-preference`, {
      method: "DELETE",
      headers: { "X-CSRF-Token": bootstrap.csrf_token },
    })).status));
  });
  if (statuses.some((status) => status !== 200)) throw new Error(`resetting saved Work views returned ${statuses.join(", ")}`);
}

module.exports = { startHostedHub, startHostedHubController, resetSavedWorkViews, STARTUP_TIMEOUT_MS };
