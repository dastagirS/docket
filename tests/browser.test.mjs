import test from "node:test";
import assert from "node:assert/strict";
import { spawn, execFile } from "node:child_process";
import { promisify } from "node:util";
import { mkdtemp, mkdir, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { once } from "node:events";

const execute = promisify(execFile);
const commandTimeoutMs = 60000;
const requestTimeoutMs = 5000;
const outputBytesMax = 1048576;
const binary = resolve(process.env.DOCKET_BINARY ?? "bin/docket");

async function startServer(database) {
  const child = spawn(binary, ["--database", database, "--listen", "127.0.0.1:0"], { stdio: ["ignore", "ignore", "pipe"] });
  let output = "";
  let failure;
  child.on("error", (error) => { failure = error; });
  child.stderr.on("data", (data) => { output = (output + data.toString()).slice(-65536); });
  for (let i = 0; i < 100; i++) {
    if (failure) throw failure;
    const match = output.match(/url=(http:\/\/127\.0\.0\.1:\d+)/);
    if (match) return { child, origin: match[1] };
    if (child.exitCode !== null) throw new Error(`Server exited before readiness: ${output}`);
    await delay(50);
  }
  child.kill("SIGKILL");
  throw new Error(`Server did not start: ${output}`);
}

async function stopServer(server, signal = "SIGTERM") {
  if (server.child.exitCode !== null || server.child.signalCode !== null) return;
  const exited = once(server.child, "exit", { signal: AbortSignal.timeout(requestTimeoutMs) });
  server.child.kill(signal);
  try { await exited; } catch (error) { server.child.kill("SIGKILL"); throw error; }
}

async function request(origin, path, method = "GET", body, version) {
  const response = await fetch(origin + path, { method, headers: { "Content-Type": "application/json", ...(version ? { "If-Match": `"${version}"` } : {}) }, body: body ? JSON.stringify(body) : undefined, signal: AbortSignal.timeout(requestTimeoutMs) });
  const value = await response.json();
  assert.ok(response.ok, `${method} ${path}: ${response.status} ${JSON.stringify(value)}`);
  return value;
}

test("real browser: forms, draft preservation, navigation races, conflicts, responsive UI", { timeout: 180000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-browser-"));
  const session = `docket-test-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    await browser("open", server.origin);
    assert.match(await browser("eval", `(async () => {
      await document.fonts.ready;
      if (![...document.fonts].some(face => face.family === 'Manrope' && face.status === 'loaded')) throw new Error('Bundled Manrope font failed to load');
      if (!getComputedStyle(document.body).fontFamily.startsWith('Manrope')) throw new Error('Interface font not applied');
      if (document.querySelector('script[type="module"]')?.getAttribute('src') !== '/assets/app.js') throw new Error('Vite module entry missing');
      if (document.querySelector('.icon use').getBBox().width <= 0) throw new Error('SVG sprite rendered empty');
      return 'PASS';
    })()`), /PASS/);
    const pageResponse = await fetch(server.origin + '/projects/1', { signal: AbortSignal.timeout(requestTimeoutMs) });
    assert.equal(pageResponse.status, 200);
    const policy = pageResponse.headers.get('content-security-policy');
    assert.match(policy, /script-src 'self'/);
    assert.doesNotMatch(policy, /unsafe-inline|unsafe-eval/);
    assert.match(await browser("eval", `(() => {
      for (const selector of ['#add-project', '#sidebar-new', '#welcome-new', '#board-view', '#list-view', '#refresh', '.search-label']) {
        const icon = document.querySelector(selector).querySelector('svg');
        if (!icon || icon.getAttribute('aria-hidden') !== 'true') throw new Error('Missing decorative SVG: ' + selector);
        const bounds = icon.getBoundingClientRect();
        if (selector === '#add-project' && (bounds.width !== 16 || bounds.height !== 16)) throw new Error('Unexpected icon size');
      }
      return 'PASS';
    })()`), /PASS/);
    const sprite = await fetch(server.origin + '/assets/icons.svg', { signal: AbortSignal.timeout(requestTimeoutMs) });
    assert.equal(sprite.status, 200);
    assert.match(sprite.headers.get('content-type'), /image\/svg\+xml/);
    assert.match(await sprite.text(), /id="plus"/);
    await browser("click", "#welcome-new");
    await browser("fill", "#project-title", "Website");
    assert.match(await browser("eval", "document.getElementById('project-key').value"), /WEBSI/);
    await browser("fill", "#project-key", "WEB");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "location.pathname === '/projects/1'");
    await browser("click", "#new-ticket");
    await browser("fill", "#ticket-title", "<img src=x onerror=window.untrustedExecuted=true>");
    await browser("fill", "#ticket-description", "<script>window.untrustedExecuted=true</script>");
    await browser("click", "#save-ticket");
    await browser("wait", ".ticket-card");
    assert.match(await browser("eval", `(() => {
      const card = document.querySelector('.ticket-card');
      if (card.querySelectorAll('svg[aria-hidden="true"]').length !== 2) throw new Error('Ticket icons missing');
      if (card.getAttribute('aria-label') !== 'WEB-1: <img src=x onerror=window.untrustedExecuted=true>') throw new Error('Ticket accessible name changed');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", ".ticket-card");
    await browser("fill", "#comment-body", "Unsent review notes");
    await browser("fill", "#ticket-title", "Ship the home page");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('ticket-dialog').open) throw new Error('Ticket save closed editor');
      if (document.getElementById('comment-body').value !== 'Unsent review notes') throw new Error('Comment draft was erased');
      if (window.untrustedExecuted) throw new Error('Stored text executed');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#post-comment");
    await browser("wait", "--fn", "document.querySelector('.comment-body')?.textContent === 'Unsent review notes'");
    await browser("select", "#ticket-status", "In Progress");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    await browser("eval", "document.getElementById('description-preview').scrollIntoView({block:'center'}); true");
    await browser("click", "#edit-description");
    await browser("fill", "#ticket-description", "Keep typography restrained. Add a short introduction and a clear link to recent work.");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    await browser("click", "#close-ticket");
    await browser("click", "#list-view");
    await browser("wait", ".list-table");
    await browser("click", "#board-view");
    const second = await request(server.origin, "/api/projects", "POST", { name: "Release notes", key: "NOTES" });
    assert.equal(second.id, 2);
    await browser("click", "#refresh");
    await browser("wait", "--fn", "document.querySelectorAll('.project-link').length === 2");
    // Delay a real fetch, rather than mocking application responses or routing.
    await browser("eval", `window.originalFetch = window.fetch; window.releaseDelayed = null;
      window.fetch = (input, options) => input === '/api/projects/1'
        ? new Promise(resolve => { window.releaseDelayed = () => resolve(window.originalFetch(input, options)); })
        : window.originalFetch(input, options);
      document.querySelectorAll('.project-link')[0].click(); true`);
    await browser("wait", "--fn", "window.releaseDelayed !== null");
    await browser("eval", "document.querySelectorAll('.project-link')[1].click(); true");
    await browser("wait", "--fn", "location.pathname === '/projects/2'");
    await browser("eval", "window.fetch = window.originalFetch; window.releaseDelayed(); true");
    await browser("wait", "--load", "networkidle");
    assert.match(await browser("eval", `(() => {
      if (location.pathname !== '/projects/2' || document.getElementById('project-name').textContent !== 'Release notes') throw new Error('Older navigation won');
      return 'PASS';
    })()`), /PASS/);
    await browser("eval", `window.originalFetch = window.fetch; window.releaseDelayed = null;
      window.fetch = (input, options) => input === '/api/projects/2' && (!options.method || options.method === 'GET')
        ? new Promise(resolve => { window.releaseDelayed = () => resolve(window.originalFetch(input, options)); })
        : window.originalFetch(input, options);
      document.getElementById('refresh').click(); true`);
    await browser("wait", "--fn", "window.releaseDelayed !== null");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-general");
    await request(server.origin, "/api/projects/2", "PATCH", { name: "Authoritative release notes", statuses: second.statuses }, second.version);
    await browser("eval", "window.fetch = window.originalFetch; window.releaseDelayed(); true");
    await browser("wait", "--fn", "document.getElementById('project-name').textContent === 'Authoritative release notes'");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('save-project').disabled");
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('project-error').textContent.includes('Changed since')) throw new Error('Stale project form was accepted');
      return 'PASS';
    })()`), /PASS/);
    assert.equal((await request(server.origin, "/api/projects/2")).name, "Authoritative release notes");
    await browser("click", "#cancel-project");
    await browser("open", `${server.origin}/projects/1`);
    const screenshots = process.env.DOCKET_SCREENSHOTS;
    if (screenshots) {
      await mkdir(screenshots, { recursive: true });
      await browser("set", "viewport", "1440", "1000");
      await browser("screenshot", join(screenshots, "board-desktop.png"));
      await browser("click", ".ticket-card");
      await browser("screenshot", join(screenshots, "ticket-desktop.png"));
      await browser("set", "viewport", "390", "844");
      await browser("screenshot", join(screenshots, "ticket-phone.png"));
      await browser("click", "#close-ticket");
      await browser("screenshot", join(screenshots, "board-phone.png"));
    }
    await browser("set", "viewport", "390", "844");
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('add-project').getClientRects().length) throw new Error('New project action is hidden on phone widths');
      if (getComputedStyle(document.getElementById('sidebar-new')).display !== 'none') throw new Error('Redundant sidebar action should be hidden on phone widths');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#add-project");
    await browser("fill", "#project-title", "Recovery check");
    await browser("fill", "#project-key", "RECOVER");
    await browser("eval", `window.originalFetch = window.fetch;
      window.fetch = (input, options) => {
        if (input.startsWith('/api/projects?after=')) { window.fetch = window.originalFetch; return Promise.reject(new TypeError('Simulated list refresh failure')); }
        return window.originalFetch(input, options);
      }; true`);
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('save-project').disabled");
    assert.match(await browser("eval", `(() => {
      const notice = document.getElementById('notification');
      if (notice.hidden || !notice.textContent.includes('Simulated list refresh failure')) throw new Error('Refresh failure was hidden');
      return 'PASS';
    })()`), /PASS/);
    const projects = await request(server.origin, '/api/projects');
    assert.ok(projects.items.some((project) => project.key === 'RECOVER'), 'The write must have committed before the refresh failed');
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("real process: replay survives SIGKILL and a consistent backup", { timeout: 30000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-restart-"));
  const database = join(directory, "test.sqlite");
  const backup = join(directory, "backup.sqlite");
  let server = await startServer(database);
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Persistence", key: "KEEP" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Survive process loss" });
    const feed = `/api/projects/${project.id}/events?after=1`;
    const expected = await request(server.origin, feed);
    assert.equal(expected.items.length, 1);
    assert.equal(expected.items[0].data.id, ticket.id);
    await stopServer(server, "SIGKILL");
    server = await startServer(database);
    assert.deepEqual(await request(server.origin, feed), expected);
    await execute(binary, ["--database", database, "--backup-to", backup], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax });
    await stopServer(server);
    server = await startServer(backup);
    assert.deepEqual(await request(server.origin, feed), expected);
  } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
});

test("workflow editor: preview, inline rows, ordering, bounds, validation, and persistence", { timeout: 180000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-workflow-"));
  const session = `docket-workflow-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => {
    if (arguments_[0] === "click") {
      // The driver does not reliably scroll nested dialogs before clicking; hit-test to avoid masked controls.
      await execute("agent-browser", ["--session", session, "eval", `(() => {
        const control = document.querySelector(${JSON.stringify(arguments_[1])});
        if (!control) throw new Error('Workflow control is missing');
        control.scrollIntoView({block:'center'});
        const bounds = control.getBoundingClientRect();
        if (!control.contains(document.elementFromPoint(bounds.left + bounds.width / 2, bounds.top + bounds.height / 2))) throw new Error('Workflow control is covered or unreachable');
        return true;
      })()`], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax });
    }
    return (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  };
  const check = async (expression, message) => {
    assert.match(await browser("eval", `(() => { if (!(${expression})) throw new Error(${JSON.stringify(message)}); return 'PASS'; })()`), /PASS/);
  };
  try {
    await browser("open", server.origin);
    await browser("click", "#welcome-new");
    await check("document.querySelectorAll('.status-chip').length === 5", "New projects should show five compact default status chips");
    await check("document.getElementById('workflow-editor').hidden", "New-project workflow editor should start collapsed");
    await browser("fill", "#project-title", "Workflow test");
    await browser("fill", "#project-key", "FLOW");
    const screenshots = process.env.DOCKET_SCREENSHOTS;
    if (screenshots) {
      await mkdir(screenshots, { recursive: true });
      await browser("set", "viewport", "1440", "1000");
      await browser("screenshot", join(screenshots, "workflow-new-desktop.png"));
    }
    await browser("set", "viewport", "1280", "720");
    await browser("click", "#workflow-toggle");
    await check("document.querySelectorAll('.status-name').length === 5 && !document.getElementById('workflow-editor').hidden", "Customize should reveal inline status rows");
    await check("document.querySelectorAll('.status-default').length === 1 && document.querySelector('.status-row:first-child .status-default')?.textContent === 'Default'", "The first status should have one clear default indicator");
    await check("!document.getElementById('workflow-default-help') && document.querySelectorAll('#workflow-editor .workflow-hint').length === 1", "Workflow narration must not return; the Default chip states it");
    await check("document.querySelector('.workflow-heading #status-count').textContent === '5 / 12'", "Status capacity should be visible in the section heading");
    await check("document.getElementById('workflow-toggle').textContent.includes('Collapse')", "Expanded workflow should have a clear collapse action");
    await check("document.querySelectorAll('.status-up,.status-down').length === 0", "Arrow buttons should be removed");
    await browser("fill", ".status-row:first-child .status-name", "Ideas");
    await browser("eval", "document.querySelector('.status-name').focus(); true");
    await browser("press", "Alt+ArrowDown");
    await check("document.querySelectorAll('.status-name')[1].value === 'Ideas'", "Moving a status must retain its edited name");
    await check("document.querySelector('.status-row:first-child .status-name').value === 'In Progress' && document.querySelector('.status-row:first-child .status-default')?.textContent === 'Default'", "Default indicator should follow the first position after reordering");
    await browser("eval", "document.querySelectorAll('.status-name')[1].focus(); true");
    await browser("press", "Alt+ArrowUp");
    await check("document.querySelector('.status-name').value === 'Ideas'", "Moving a status up must retain its edited name");
    await browser("eval", "document.querySelector('.status-name').focus(); true");
    await browser("press", "Alt+ArrowDown");
    await browser("fill", ".status-row:first-child .status-name", "In Review");
    await browser("click", "#workflow-toggle");
    await browser("click", "#save-project");
    await check("document.getElementById('status-error').textContent.includes('unique')", "Duplicate status names should be rejected inline");
    await check("!document.getElementById('workflow-editor').hidden && document.activeElement.classList.contains('status-name')", "Validation must reveal and focus invalid names in a collapsed editor");
    assert.equal((await request(server.origin, "/api/projects")).items.length, 0);
    await browser("fill", ".status-row:first-child .status-name", "");
    await browser("click", "#save-project");
    await check("document.getElementById('status-error').textContent.includes('name')", "Blank status names should be rejected inline");
    await browser("fill", ".status-row:first-child .status-name", "😀".repeat(26));
    await browser("click", "#save-project");
    await check("document.getElementById('status-error').textContent.includes('100')", "Status names must respect the API byte limit");
    await browser("fill", ".status-row:first-child .status-name", "Queued");
    await browser("click", ".status-row:last-child .status-remove");
    await browser("wait", "--fn", "document.querySelectorAll('.status-row').length === 4");
    await browser("click", "#add-status");
    await browser("wait", "--fn", "document.querySelectorAll('.status-row').length === 5");
    await browser("fill", ".status-row:last-child .status-name", "Shipped");
    for (let i = 5; i < 12; i++) {
      await browser("click", "#add-status");
      await browser("wait", "--fn", `document.querySelectorAll('.status-row').length === ${i + 1}`);
    }
    await check("document.querySelectorAll('.status-row').length === 12 && document.getElementById('add-status').disabled", "Workflow must stop at twelve statuses");
    await check("(() => { const button = document.getElementById('add-status').getBoundingClientRect(); const dialog = document.getElementById('project-dialog').getBoundingClientRect(); return button.top >= Math.max(0, dialog.top) && button.bottom <= Math.min(innerHeight, dialog.bottom); })()", "Workflow actions must remain visible at the status limit in a short viewport");
    for (let i = 12; i > 5; i--) {
      await browser("click", ".status-row:last-child .status-remove");
      await browser("wait", "--fn", `document.querySelectorAll('.status-row').length === ${i - 1}`);
    }
    await browser("click", "#workflow-toggle");
    await check("[...document.querySelectorAll('.status-chip')].map(node => node.textContent).join('|') === 'Queued|Ideas|Blocked|In Review|Shipped'", "Collapsed preview must preserve custom order and names");
    await browser("click", "#workflow-toggle");
    if (screenshots) {
      await browser("set", "viewport", "1440", "1000");
      await browser("screenshot", join(screenshots, "workflow-editor-desktop.png"));
      await browser("set", "viewport", "390", "844");
      await browser("screenshot", join(screenshots, "workflow-editor-phone.png"));
    }
    await browser("click", "#save-project");
    await browser("wait", "--fn", "location.pathname === '/projects/1'");
    const expected = ["Queued", "Ideas", "Blocked", "In Review", "Shipped"];
    assert.deepEqual((await request(server.origin, "/api/projects/1")).statuses, expected);
    const defaultTicket = await request(server.origin, "/api/projects/1/tickets", "POST", { title: "Keep this status in use" });
    assert.equal(defaultTicket.status, expected[0], "New tickets should start in the first saved status");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-statuses");
    await check("!document.getElementById('workflow-editor').hidden && document.querySelector('.status-name').value === 'Queued'", "Project settings should open the saved editor directly");
    await browser("fill", ".status-row:first-child .status-name", "Removed name");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('save-project').disabled");
    await check("document.getElementById('project-error').textContent.includes('Move tickets')", "In-use status protection must remain enforced by the API");
    assert.deepEqual((await request(server.origin, "/api/projects/1")).statuses, expected);
    await browser("fill", ".status-row:first-child .status-name", "Queued");
    for (let i = 5; i > 1; i--) {
      await browser("click", ".status-row:last-child .status-remove");
      await browser("wait", "--fn", `document.querySelectorAll('.status-row').length === ${i - 1}`);
    }
    await check("document.querySelector('.status-remove').disabled && document.querySelectorAll('.status-row').length === 1", "The final status must not be removable");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open");
    assert.deepEqual((await request(server.origin, "/api/projects/1")).statuses, ["Queued"]);
    await browser("click", "#add-project");
    await check("document.getElementById('workflow-editor').hidden && document.querySelectorAll('.status-chip').length === 5", "A fresh project must reset custom drafts to the defaults");
  } catch (error) {
    const diagnostics = await browser("eval", "JSON.stringify({rows:document.querySelectorAll('.status-row').length,addDisabled:document.getElementById('add-status').disabled,editorHidden:document.getElementById('workflow-editor').hidden,dialogOpen:document.getElementById('project-dialog').open})").catch(() => "Browser diagnostics unavailable");
    console.error(diagnostics);
    if (process.env.DOCKET_SCREENSHOTS) await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "workflow-failure.png")).catch(() => console.error("Failure screenshot unavailable"));
    throw error;
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("Svelte ticket panel: stale writes require reload and keep the authoritative ticket", { timeout: 30000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-ticket-conflict-"));
  const session = `docket-conflict-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Conflicts", key: "LOCK" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Initial title" });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", ".ticket-card");
    await browser("wait", "--fn", "document.getElementById('ticket-dialog').open");
    const authoritative = await request(server.origin, path, "PATCH", { title: "Authoritative title" }, ticket.version);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-error').textContent.includes('Changed since')");
    assert.match(await browser("eval", `(() => {
      if (document.getElementById('reload-ticket').hidden) throw new Error('Conflict reload action is missing');
      if (!document.getElementById('ticket-dialog').open) throw new Error('Conflict closed the ticket panel');
      return 'PASS';
    })()`), /PASS/);
    assert.deepEqual(await request(server.origin, path), authoritative);
    await browser("click", "#reload-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-title').value === 'Authoritative title'");
    await browser("fill", "#comment-body", "Reviewed after reload");
    await browser("click", "#post-comment");
    await browser("wait", "--fn", "document.querySelector('.comment-body')?.textContent === 'Reviewed after reload'");
    assert.equal((await request(server.origin, path)).version, authoritative.version + 1);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

async function grantClipboardRead(browser, origin) {
  const connection = JSON.parse(await browser("get", "cdp-url", "--json"));
  assert.equal(connection.success, true);
  assert.ok(connection.data.cdpUrl.startsWith("ws://127.0.0.1:"));
  const socket = new WebSocket(connection.data.cdpUrl);
  try {
    await once(socket, "open", { signal: AbortSignal.timeout(requestTimeoutMs) });
    const command = async (id, method, parameters) => {
      const received = once(socket, "message", { signal: AbortSignal.timeout(requestTimeoutMs) });
      socket.send(JSON.stringify({ id, method, params: parameters }));
      const [message] = await received;
      const response = JSON.parse(message.data);
      assert.equal(response.id, id);
      assert.equal(response.error, undefined);
      return response.result;
    };
    const targets = await command(1, "Target.getTargets", {});
    const target = targets.targetInfos.find((item) => item.url.startsWith(origin + "/"));
    assert.ok(target, "Disposable application tab must exist");
    const contexts = await command(2, "Target.getBrowserContexts", {});
    // Default-context IDs can appear on targets but are not accepted by grantPermissions.
    const context = contexts.browserContextIds.includes(target.browserContextId) ? { browserContextId: target.browserContextId } : {};
    await command(3, "Browser.grantPermissions", { origin, permissions: ["clipboardReadWrite", "clipboardSanitizedWrite"], ...context });
    // Chromium removes this permission override when its CDP connection closes.
    return socket;
  } catch (error) { socket.close(); throw error; }
}

test("project actions: copy stable URL, delete-to-archive from settings, and restore", { timeout: 45000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-project-actions-"));
  const session = `docket-actions-${process.pid}`;
  let clipboardConnection;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Keep this project", key: "KEEP" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Keep this ticket" });
    const commentsPath = `/api/projects/${project.id}/tickets/${ticket.id}/comments`;
    await request(server.origin, commentsPath, "POST", { body: "Keep this discussion" }, ticket.version);
    const comments = await request(server.origin, commentsPath);
    const url = `${server.origin}/projects/${project.id}`;
    await browser("open", url);
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('copy-project-url')) throw new Error('Copy project URL action is missing');
      if (document.querySelector('.header-actions #archive-project')) throw new Error('Project deletion should be in settings, not the header');
      return 'PASS';
    })()`), /PASS/);
    clipboardConnection = await grantClipboardRead(browser, server.origin);
    await browser("click", "#copy-project-url");
    assert.ok((await browser("clipboard", "read")).includes(url), "Clipboard should contain the stable project URL");
    await browser("eval", "Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async () => { throw new Error('Clipboard unavailable'); } } }); true");
    await browser("click", "#copy-project-url");
    await browser("wait", "--fn", "document.getElementById('copy-link-dialog').open");
    assert.match(await browser("eval", "document.getElementById('project-url').value"), new RegExp(url.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
    await browser("click", "#close-copy-link");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    await browser("eval", "window.confirm = () => false; true");
    await browser("click", "#archive-project");
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).archived, false);
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", "#archive-project");
    await browser("wait", "--fn", "!document.getElementById('archived-banner').hidden");
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).archived, true);
    assert.deepEqual(await request(server.origin, commentsPath), comments);
    await browser("click", "#active-projects");
    await browser("wait", "--fn", "document.querySelectorAll('.project-link').length === 0");
    await browser("click", "#archived-projects");
    await browser("wait", "--fn", "document.querySelectorAll('.project-link').length === 1");
    await browser("open", url);
    await browser("wait", "--fn", "!document.getElementById('archived-banner').hidden");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    await browser("click", "#archive-project");
    await browser("wait", "--fn", "document.getElementById('archived-banner').hidden");
    const restored = await request(server.origin, `/api/projects/${project.id}`);
    assert.equal(restored.archived, false);
    assert.equal(restored.id, project.id);
    assert.equal(restored.key, project.key);
    assert.equal((await request(server.origin, "/api/projects")).items.length, 1);
    assert.deepEqual(await request(server.origin, commentsPath), comments);
    await browser("set", "viewport", "390", "844");
    assert.match(await browser("eval", `(() => {
      for (const id of ['copy-project-url', 'project-settings', 'archived-projects']) {
        const bounds = document.getElementById(id).getBoundingClientRect();
        if (bounds.width <= 0 || bounds.left < 0 || bounds.right > innerWidth) throw new Error('Project action is offscreen: ' + id);
      }
      return 'PASS';
    })()`), /PASS/);
  } finally {
    clipboardConnection?.close();
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("live updates: external changes sync without reload or losing drafts and pagination", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-live-"));
  const session = `docket-live-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Live board", key: "LIVE" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Initial title" });
    for (let i = 0; i < 100; i++) await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: `Other ticket ${i}` });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", ".ticket-card");
    await browser("eval", "window.liveDocumentMarker = 'same-document'; true");
    await browser("click", "#load-tickets");
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 101");
    await request(server.origin, path, "PATCH", { title: "Updated from API" }, ticket.version);
    await browser("wait", "--fn", "document.querySelector('.card-title')?.textContent === 'Updated from API'");
    assert.match(await browser("eval", "document.querySelectorAll('.ticket-card').length"), /101/);
    await browser("click", ".ticket-card");
    await browser("wait", "--fn", "document.getElementById('ticket-dialog').open");
    const current = await request(server.origin, path);
    await request(server.origin, path, "PATCH", { description: "Fresh description" }, current.version);
    await browser("wait", "--fn", "document.getElementById('ticket-description').value === 'Fresh description'");
    await browser("fill", "#ticket-title", "Unsaved local title");
    await browser("fill", "#comment-body", "Unsent local comment");
    const latest = await request(server.origin, path);
    const changed = await request(server.origin, path, "PATCH", { title: "Authoritative remote title" }, latest.version);
    await request(server.origin, path + "/comments", "POST", { body: "Remote discussion update" }, changed.version);
    await browser("wait", "--fn", "document.querySelector('.comment-body')?.textContent === 'Remote discussion update'");
    assert.match(await browser("eval", `(() => {
      if (document.getElementById('ticket-title').value !== 'Unsaved local title') throw new Error('Live update erased ticket draft');
      if (document.getElementById('comment-body').value !== 'Unsent local comment') throw new Error('Live update erased comment draft');
      if (document.getElementById('reload-ticket').hidden) throw new Error('Changed draft needs a reload action');
      if (document.querySelectorAll('.ticket-card').length !== 101) throw new Error('Live update reset pagination');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-error').textContent.includes('Changed since')");
    assert.equal((await request(server.origin, path)).title, "Authoritative remote title");
    await request(server.origin, `/api/projects/${project.id}`, "PATCH", { archived: true }, project.version);
    await browser("wait", "--fn", "!document.getElementById('archived-banner').hidden");
    await request(server.origin, "/api/projects", "POST", { name: "Another live project", key: "NEXT" });
    await browser("wait", "--fn", "document.getElementById('active-projects').textContent.includes('1')");
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", "#close-ticket");
    await browser("fill", "#search", "Authoritative");
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 1");
    const searchable = await request(server.origin, path);
    await request(server.origin, path, "PATCH", { title: "Authoritative revised" }, searchable.version);
    await browser("wait", "--fn", "document.querySelector('.card-title')?.textContent === 'Authoritative revised'");
    assert.match(await browser("eval", `(() => {
      if (window.liveDocumentMarker !== 'same-document') throw new Error('Live sync reloaded the page');
      if (document.getElementById('search').value !== 'Authoritative') throw new Error('Live sync erased search');
      if (document.querySelectorAll('.ticket-card').length !== 1) throw new Error('Live sync lost the search filter');
      return 'PASS';
    })()`), /PASS/);
    const archivable = await request(server.origin, path);
    const archived = await request(server.origin, path, "PATCH", { archived: true }, archivable.version);
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 0");
    await browser("click", "#archived-tickets");
    await browser("wait", ".ticket-card");
    await request(server.origin, path, "PATCH", { archived: false }, archived.version);
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 0");
    await browser("click", "#active-tickets");
    await browser("wait", ".ticket-card");
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("ticket archive: reversible removal keeps records and unsent comments", { timeout: 45000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-ticket-archive-"));
  const session = `docket-ticket-archive-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Ticket archive", key: "TARC" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Retain this ticket", description: "Retain the description" });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await request(server.origin, path + "/comments", "POST", { body: "Retain this comment" }, ticket.version);
    const comments = await request(server.origin, path + "/comments");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", ".ticket-card");
    await browser("wait", "--fn", "document.getElementById('ticket-dialog').open");
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('archive-ticket')) throw new Error('Ticket archive action is missing');
      return 'PASS';
    })()`), /PASS/);
    await browser("fill", "#comment-body", "Unsent comment survives archiving");
    await browser("eval", "window.confirm = () => false; true");
    await browser("click", "#archive-ticket");
    assert.equal((await request(server.origin, path)).archived, false);
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", "#archive-ticket");
    await browser("wait", "--fn", "!document.getElementById('ticket-archived-banner').hidden");
    assert.match(await browser("eval", "document.getElementById('comment-body').value"), /Unsent comment survives archiving/);
    assert.equal((await request(server.origin, path)).archived, true);
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}/tickets`)).items, [], "The API must exclude archived tickets without a filter");
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}/tickets?archived=true`)).items.map((item) => item.id), [ticket.id], "Archived tickets must require an explicit API filter");
    assert.deepEqual(await request(server.origin, path + "/comments"), comments);
    await browser("click", "#close-ticket");
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 0");
    await browser("click", "#archived-tickets");
    await browser("wait", ".ticket-card");
    await browser("click", ".ticket-card");
    await browser("wait", "--fn", "!document.getElementById('ticket-archived-banner').hidden");
    await browser("click", "#archive-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-archived-banner').hidden");
    await browser("click", "#close-ticket");
    await browser("click", "#active-tickets");
    await browser("wait", ".ticket-card");
    const restored = await request(server.origin, path);
    assert.equal(restored.archived, false);
    assert.equal(restored.id, ticket.id);
    assert.equal(restored.title, ticket.title);
    assert.equal(restored.description, ticket.description);
    assert.deepEqual(await request(server.origin, path + "/comments"), comments);
    assert.equal((await request(server.origin, path + "/history")).items.length, 4);
    await browser("click", ".ticket-card");
    await browser("fill", "#ticket-title", "Unsaved changes");
    await browser("click", "#archive-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-error').textContent.includes('Save or discard')");
    assert.equal((await request(server.origin, path)).archived, false);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("assignee: free-text create, edit, clear, safe rendering, and live draft preservation", { timeout: 45000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-assignee-"));
  const session = `docket-assignee-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Assignments", key: "WHO" });
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", "#new-ticket");
    assert.match(await browser("eval", `(() => {
      const input = document.getElementById('ticket-assignee');
      if (!input) throw new Error('Free-text assignee field is missing');
      if (input.value !== '') throw new Error('New tickets should be unassigned');
      return 'PASS';
    })()`), /PASS/);
    await browser("fill", "#ticket-title", "Assigned ticket");
    await browser("fill", "#ticket-assignee", "  Morgan  ");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.querySelector('.card-assignee span')?.textContent === 'Morgan'");
    const created = (await request(server.origin, `/api/projects/${project.id}/tickets`)).items[0];
    assert.equal(created.assignee, "Morgan");
    const path = `/api/projects/${project.id}/tickets/${created.id}`;
    await browser("click", ".ticket-card");
    await browser("fill", "#ticket-assignee", "Casey");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    const saved = await request(server.origin, path);
    assert.equal(saved.assignee, "Casey");
    await request(server.origin, path, "PATCH", { assignee: "Remote owner" }, saved.version);
    await browser("wait", "--fn", "document.getElementById('ticket-assignee').value === 'Remote owner'");
    await browser("fill", "#ticket-assignee", "Unsaved assignee");
    await browser("fill", "#comment-body", "Unsent assignment note");
    const remote = await request(server.origin, path);
    await request(server.origin, path, "PATCH", { assignee: "Authoritative owner" }, remote.version);
    await browser("wait", "--fn", "!document.getElementById('reload-ticket').hidden");
    assert.match(await browser("eval", `(() => {
      if (document.getElementById('ticket-assignee').value !== 'Unsaved assignee') throw new Error('Live sync erased assignee draft');
      if (document.getElementById('comment-body').value !== 'Unsent assignment note') throw new Error('Live sync erased comment');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-error').textContent.includes('Changed since')");
    assert.equal((await request(server.origin, path)).assignee, "Authoritative owner");
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", "#reload-ticket");
    await browser("wait", "--fn", "document.getElementById('ticket-assignee').value === 'Authoritative owner'");
    await browser("fill", "#ticket-assignee", "");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    assert.equal((await request(server.origin, path)).assignee, "");
    const literal = "<img src=x onerror=window.assignmentExecuted=true>";
    await browser("fill", "#ticket-assignee", literal);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    await browser("click", "#close-ticket");
    await browser("click", "#list-view");
    assert.match(await browser("eval", `(() => {
      if (document.querySelector('.list-assignee').textContent !== ${JSON.stringify(literal)}) throw new Error('Assignee not displayed literally in list');
      if (document.querySelector('.list-assignee img') || window.assignmentExecuted) throw new Error('Assignee executed as HTML');
      return 'PASS';
    })()`), /PASS/);
    await browser("set", "viewport", "390", "844");
    assert.match(await browser("eval", `(() => {
      const bounds = document.querySelector('.list-assignee').getBoundingClientRect();
      if (bounds.width <= 0 || bounds.left < 0 || bounds.right > innerWidth) throw new Error('Assignee column is offscreen on phone');
      return 'PASS';
    })()`), /PASS/);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("labels: project vocabulary, ticket selection, board filter, and in-use protection", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-labels-"));
  const session = `docket-labels-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Labels", key: "TAG", labels: ["ui", "api"] });
    await browser("open", `${server.origin}/projects/${project.id}`);
    const screenshots = process.env.DOCKET_SCREENSHOTS;
    if (screenshots) await mkdir(screenshots, { recursive: true });
    await browser("click", "#new-ticket");
    if (screenshots) await browser("screenshot", join(screenshots, "labels-ticket-1440.png"));
    assert.match(await browser("eval", `(() => {
      const chips = [...document.querySelectorAll('.label-chip.selectable')].map(chip => chip.textContent.trim());
      if (chips.join(',') !== 'ui,api') throw new Error('Ticket picker must offer exactly the project labels: ' + chips.join(','));
      if (!document.getElementById('ticket-labels-label')) throw new Error('Label field is not labelled');
      return 'PASS';
    })()`), /PASS/);
    await browser("fill", "#ticket-title", "Tagged ticket");
    await browser("eval", "document.querySelector('.label-chip.selectable').scrollIntoView({block:'center'}); true");
    await browser("click", ".label-chip.selectable");
    assert.match(await browser("eval", `(() => {
      const chip = document.querySelector('.label-chip.selectable');
      if (chip.getAttribute('aria-pressed') !== 'true') throw new Error('Selected label is not announced as pressed');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.querySelector('.card-labels .label-chip')?.textContent.trim() === 'ui'");
    const tagged = (await request(server.origin, `/api/projects/${project.id}/tickets`)).items[0];
    assert.deepEqual(tagged.labels, ["ui"]);
    await browser("click", "#new-ticket");
    await browser("fill", "#ticket-title", "Untagged ticket");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 2");
    await browser("eval", `(() => {
      const select = document.getElementById('label-filter');
      if (!select) throw new Error('Label filter is missing');
      if ([...select.options].map(option => option.value).join(',') !== ',ui,api') throw new Error('Filter must list every project label once');
      select.value = 'ui';
      select.dispatchEvent(new Event('change', { bubbles: true }));
      return 'PASS';
    })()`);
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 1");
    assert.match(await browser("eval", `(() => {
      if (!document.querySelector('.ticket-card').textContent.includes('Tagged ticket')) throw new Error('Filter kept the wrong ticket');
      const select = document.getElementById('label-filter');
      select.value = '';
      select.dispatchEvent(new Event('change', { bubbles: true }));
      return 'PASS';
    })()`), /PASS/);

    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-labels");
    await browser("fill", "#label-input", " Docs ");
    await browser("click", "#add-label");
    assert.match(await browser("eval", `(() => {
      const chips = [...document.querySelectorAll('#label-chips .label-chip')].map(chip => chip.textContent.trim());
      if (chips.join(',') !== 'ui,api,docs') throw new Error('New label was not normalized and appended: ' + chips.join(','));
      return 'PASS';
    })()`), /PASS/);
    if (screenshots) await browser("screenshot", join(screenshots, "labels-settings-1440.png"));
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open");
    const extended = await request(server.origin, `/api/projects/${project.id}`);
    assert.deepEqual(extended.labels, ["ui", "api", "docs"]);

    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-labels");
    await browser("eval", `(() => {
      const remove = [...document.querySelectorAll('#label-chips .label-chip')].find(chip => chip.textContent.trim().startsWith('ui'));
      if (!remove) throw new Error('Cannot find the ui label to remove');
      remove.querySelector('button').click();
      return 'PASS';
    })()`);
    await browser("click", "#save-project");
    await browser("wait", "--fn", "document.getElementById('project-error').textContent.includes('Remove label ui')");
    assert.match(await browser("eval", `(() => {
      if (!document.getElementById('project-dialog').open) throw new Error('A rejected save must keep the settings open');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#cancel-project");
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}`)).labels, ["ui", "api", "docs"], "Rejected removal must not change stored labels");

    await browser("set", "viewport", "1440", "900");
    await browser("wait", "--fn", "document.querySelectorAll('.ticket-card').length === 2");
    if (screenshots) await browser("screenshot", join(screenshots, "labels-board-1440.png"));
    await browser("set", "viewport", "390", "844");
    assert.match(await browser("eval", `(() => {
      for (const chip of document.querySelectorAll('.card-labels .label-chip')) {
        const bounds = chip.getBoundingClientRect();
        if (bounds.width <= 0 || bounds.left < 0 || bounds.right > innerWidth) throw new Error('Label chip overflows the phone board');
      }
      return 'PASS';
    })()`), /PASS/);
    if (screenshots) await browser("screenshot", join(screenshots, "labels-board-390.png"));
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("project settings: gear entry, delete-to-archive help, cancellation, stale restore, and phone layout", { timeout: 45000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-settings-"));
  const session = `docket-settings-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Settings example", key: "PREF" });
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", "#project-settings");
    assert.match(await browser("eval", `(() => {
      const button = document.getElementById('project-settings');
      if (button.textContent.trim() || !button.querySelector('use')?.getAttribute('href').endsWith('#settings')) throw new Error('Project settings should use a gear icon, not text');
      if (button.getAttribute('aria-label') !== 'Project settings' || button.title !== 'Project settings') throw new Error('Gear action needs an accessible label and tooltip');
      if (document.querySelector('.header-actions #archive-project')) throw new Error('Delete should not be in the board header');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    await browser("wait", "--fn", "document.getElementById('project-dialog').open");
    assert.match(await browser("eval", `(() => {
      const button = document.getElementById('archive-project');
      if (!document.getElementById('project-form').contains(button) || button.type !== 'button') throw new Error('Delete action must live in settings without submitting edits');
      if (!button.textContent.includes('Delete project')) throw new Error('Delete action label is missing');
      const help = document.getElementById(button.getAttribute('aria-describedby')).textContent.toLowerCase();
      if (!help.includes('archived') || !help.includes('restore') || !help.includes('history')) throw new Error('Delete helper must explain reversible archival and retained history');
      return 'PASS';
    })()`), /PASS/);
    const screenshots = process.env.DOCKET_SCREENSHOTS;
    if (screenshots) {
      await mkdir(screenshots, { recursive: true });
      await browser("set", "viewport", "1440", "1000");
      await browser("screenshot", join(screenshots, "project-settings-desktop.png"));
      await browser("set", "viewport", "1280", "720");
    }
    await browser("click", "#settings-nav-general");
    await browser("fill", "#project-title", "Unsaved settings name");
    await browser("eval", "window.confirm = message => { window.lastConfirmation = message; return false; }; true");
    await browser("click", "#settings-nav-danger");
    await browser("click", "#archive-project");
    assert.deepEqual(await request(server.origin, `/api/projects/${project.id}`), project);
    await browser("click", "#settings-nav-general");
    assert.match(await browser("eval", "document.getElementById('project-title').value"), /Unsaved settings name/);
    await browser("fill", "#project-title", "");
    await browser("click", "#settings-nav-danger");
    await browser("eval", "window.confirm = message => { window.lastConfirmation = message; return true; }; true");
    await browser("click", "#archive-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open && !document.getElementById('archived-banner').hidden");
    assert.match(await browser("eval", "window.lastConfirmation"), /unsaved/i);
    const archived = await request(server.origin, `/api/projects/${project.id}`);
    assert.equal(archived.archived, true);
    assert.equal(archived.name, project.name, "Delete should not silently save unsaved settings");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    const changed = await request(server.origin, `/api/projects/${project.id}`, "PATCH", { name: "Updated elsewhere", statuses: archived.statuses }, archived.version);
    await browser("wait", "--fn", "document.getElementById('project-name').textContent === 'Updated elsewhere'");
    await browser("click", "#archive-project");
    await browser("wait", "--fn", "document.getElementById('project-error').textContent.includes('Changed since')");
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).version, changed.version);
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).archived, true);
    await browser("click", "#cancel-project");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    assert.match(await browser("eval", "document.getElementById('archive-project').textContent"), /Restore project/);
    await browser("click", "#archive-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open && document.getElementById('archived-banner').hidden");
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).archived, false);
    await browser("set", "viewport", "390", "844");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-danger");
    await browser("eval", "document.getElementById('project-lifecycle').scrollIntoView({block:'nearest'}); true");
    assert.match(await browser("eval", `(() => {
      for (const id of ['archive-project', 'save-project', 'cancel-project']) {
        const bounds = document.getElementById(id).getBoundingClientRect();
        if (bounds.width <= 0 || bounds.left < 0 || bounds.right > innerWidth || bounds.top < 0 || bounds.bottom > innerHeight) throw new Error('Settings control is offscreen on phone: ' + id);
      }
      return 'PASS';
    })()`), /PASS/);
    if (screenshots) await browser("screenshot", join(screenshots, "project-settings-phone.png"));
    await browser("eval", "window.confirm = () => false; true");
    await browser("click", "#archive-project");
    assert.equal((await request(server.origin, `/api/projects/${project.id}`)).archived, false);
    await browser("click", "#cancel-project");
    await browser("click", "#add-project");
    assert.match(await browser("eval", `(() => {
      if (document.getElementById('archive-project')) throw new Error('New-project form must not offer deletion');
      return 'PASS';
    })()`), /PASS/);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("board drag: native status moves, no-op and cancelled drops, retained records, and editor fallback", { timeout: 45000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-board-drag-"));
  const session = `docket-drag-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Drag board", key: "DRAG", statuses: ["Queue", "Building", "Review"] });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Move this ticket", description: "Keep this description", assignee: "Morgan" });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    const posted = await request(server.origin, path + "/comments", "POST", { body: "Keep the discussion" }, ticket.version);
    const comments = await request(server.origin, path + "/comments");
    const targetTicket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Existing destination ticket", status: "Building" });
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", ".ticket-card");
    assert.match(await browser("eval", `(() => {
      if (!document.querySelector('.ticket-card').draggable) throw new Error('Board tickets should support dragging');
      document.addEventListener('dragstart', event => { window.nativeDragTrusted = event.isTrusted; });
      document.addEventListener('drop', event => { window.highlightedDrop = event.target.closest('.column')?.classList.contains('drop-target'); }, true);
      return 'PASS';
    })()`), /PASS/);
    await browser("drag", ".ticket-card", '.column[aria-label="Queue"]');
    assert.equal((await request(server.origin, path)).version, posted.ticket_version, "Same-column drop must not create a write");
    await browser("drag", ".ticket-card", `[data-ticket-id="${targetTicket.id}"]`);
    await browser("wait", "--fn", "document.querySelectorAll('.column[aria-label=\"Building\"] .ticket-card').length === 2 && document.querySelector('.ticket-card')?.disabled === false");
    const moved = await request(server.origin, path);
    assert.equal(moved.status, "Building");
    assert.equal(moved.version, posted.ticket_version + 1);
    assert.equal(moved.title, ticket.title);
    assert.equal(moved.description, ticket.description);
    assert.equal(moved.assignee, ticket.assignee);
    assert.deepEqual(await request(server.origin, path + "/comments"), comments);
    assert.deepEqual(await request(server.origin, `/api/projects/${project.id}/tickets/${targetTicket.id}`), targetTicket, "Dropping on a card must not modify the destination ticket");
    const history = await request(server.origin, path + "/history");
    assert.equal(history.items.at(-1).kind, "ticket.updated");
    assert.equal(history.items.at(-1).data.status, "Building");
    assert.match(await browser("eval", `(() => {
      if (window.nativeDragTrusted !== true) throw new Error('Test must exercise a native drag, not synthetic DOM events');
      if (!window.highlightedDrop) throw new Error('Valid drop target was not highlighted');
      if (document.getElementById('ticket-dialog').open) throw new Error('Dragging should not open the editor');
      if (document.querySelectorAll('.dragging,.drop-target').length) throw new Error('Drag styling was not cleaned up');
      if (document.querySelector('.column[aria-label="Queue"] .count').textContent !== '0' || document.querySelector('.column[aria-label="Building"] .count').textContent !== '2') throw new Error('Column counts did not move with the ticket');
      return 'PASS';
    })()`), /PASS/);
    await browser("drag", ".ticket-card", ".brand");
    assert.equal((await request(server.origin, path)).version, moved.version, "Dropping outside columns must not write");
    assert.match(await browser("eval", "window.nativeDragTrusted === true && !document.getElementById('ticket-dialog').open && !document.querySelector('.dragging,.drop-target')"), /true/);
    await browser("eval", "document.querySelector('.ticket-card').focus(); true");
    await browser("press", "Enter");
    await browser("wait", "--fn", "document.getElementById('ticket-dialog').open");
    assert.match(await browser("eval", "document.getElementById('ticket-status').value"), /Building/);
    await browser("click", "#close-ticket");
    await request(server.origin, path, "PATCH", { archived: true }, moved.version);
    await browser("click", "#archived-tickets");
    await browser("wait", "--fn", "document.querySelector('.ticket-card') !== null && document.getElementById('content').getAttribute('aria-busy') === 'false'");
    assert.match(await browser("eval", `(() => {
      if (document.querySelector('.ticket-card').draggable) throw new Error('Archived tickets should not be draggable');
      return 'PASS';
    })()`), /PASS/);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

async function connectNativeDrag(origin, browser) {
  const connection = JSON.parse(await browser("get", "cdp-url", "--json"));
  assert.equal(connection.success, true);
  assert.ok(connection.data.cdpUrl.startsWith("ws://127.0.0.1:"));
  const socket = new WebSocket(connection.data.cdpUrl);
  const events = new EventTarget();
  let sequence = 0;
  let pending;
  let pageSession;
  let dragData;
  socket.addEventListener("message", (message) => {
    try {
      const response = JSON.parse(message.data);
      if (response.method === "Input.dragIntercepted") {
        dragData = response.params.data;
        events.dispatchEvent(new Event("drag"));
      }
      if (pending && response.id === pending.id) {
        clearTimeout(pending.timer);
        const waiting = pending;
        pending = undefined;
        if (response.error) waiting.reject(new Error("Native drag protocol command failed"));
        else waiting.resolve(response.result);
      }
    } catch (error) {
      if (pending) { clearTimeout(pending.timer); pending.reject(error); pending = undefined; }
      socket.close();
    }
  });
  for (const event of ["error", "close"]) socket.addEventListener(event, () => {
    if (pending) { clearTimeout(pending.timer); pending.reject(new Error("Native drag protocol disconnected")); pending = undefined; }
  });
  const send = (method, parameters) => new Promise((resolve, reject) => {
    assert.equal(pending, undefined, "Only one native drag protocol command may be pending");
    const id = ++sequence;
    const timer = setTimeout(() => { pending = undefined; reject(new Error("Native drag protocol command timed out")); }, requestTimeoutMs);
    pending = { id, resolve, reject, timer };
    try { socket.send(JSON.stringify({ id, method, params: parameters, ...(pageSession ? { sessionId: pageSession } : {}) })); }
    catch (error) { clearTimeout(timer); pending = undefined; reject(error); }
  });
  try {
    await once(socket, "open", { signal: AbortSignal.timeout(requestTimeoutMs) });
    const targets = await send("Target.getTargets", {});
    const target = targets.targetInfos.find((item) => item.url.startsWith(origin + "/"));
    assert.ok(target, "Disposable drag tab must exist");
    pageSession = (await send("Target.attachToTarget", { targetId: target.targetId, flatten: true })).sessionId;
    await send("Input.setInterceptDrags", { enabled: true });
    return { send, events, get data() { return dragData; }, close() { socket.close(); } };
  } catch (error) { socket.close(); throw error; }
}

test("board drag safety: frozen versions, live polling, offline recovery, and navigation scope", { timeout: 90000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-drag-safety-"));
  const session = `docket-drag-safety-${process.pid}`;
  let nativeDrag;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  const center = async (selector) => {
    const result = JSON.parse(await browser("eval", `(() => {
      const element = document.querySelector(${JSON.stringify(selector)});
      if (!element) throw new Error('Native drag element is missing');
      const bounds = element.getBoundingClientRect();
      return {x: Math.floor(bounds.left + bounds.width / 2), y: Math.floor(bounds.top + bounds.height / 2)};
    })()`, "--json"));
    assert.equal(result.success, true);
    assert.ok(Number.isFinite(result.data.result.x) && Number.isFinite(result.data.result.y));
    return result.data.result;
  };
  try {
    const statuses = ["Queue", "Building", "Review"];
    const project = await request(server.origin, "/api/projects", "POST", { name: "Drag safety", key: "SAFE", statuses });
    const other = await request(server.origin, "/api/projects", "POST", { name: "Other board", key: "ELSE", statuses });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Frozen drag snapshot" });
    const otherTicket = await request(server.origin, `/api/projects/${other.id}/tickets`, "POST", { title: "Other board ticket" });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", "--fn", "document.querySelector('.ticket-card')?.draggable === true");
    await browser("eval", `window.originalMetadataFetch = window.fetch; window.releaseMetadataRequest = null;
      window.fetch = (input, options) => typeof input === 'string' && input.startsWith('/api/projects?after=')
        ? new Promise((resolve, reject) => { window.releaseMetadataRequest = () => window.originalMetadataFetch(input, options).then(resolve, reject); })
        : window.originalMetadataFetch(input, options); true`);
    await browser("wait", "--fn", "window.releaseMetadataRequest !== null");
    await browser("eval", "document.addEventListener('dragstart', event => { window.safetyDragTrusted = event.isTrusted; }, true); document.addEventListener('drop', event => { window.safetyDropTrusted = event.isTrusted; }, true); true");
    const source = await center(".ticket-card");
    const target = await center('.column[aria-label="Building"]');
    const dragThresholdPx = 20;
    nativeDrag = await connectNativeDrag(server.origin, browser);
    await Promise.all([
      once(nativeDrag.events, "drag", { signal: AbortSignal.timeout(requestTimeoutMs) }),
      (async () => {
        await nativeDrag.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: source.x, y: source.y });
        await nativeDrag.send("Input.dispatchMouseEvent", { type: "mousePressed", button: "left", buttons: 1, clickCount: 1, x: source.x, y: source.y });
        // Chromium needs both held-button fields to initiate a native HTML drag through CDP.
        await nativeDrag.send("Input.dispatchMouseEvent", { type: "mouseMoved", button: "left", buttons: 1, x: source.x + dragThresholdPx, y: source.y });
        await nativeDrag.send("Input.dispatchMouseEvent", { type: "mouseMoved", button: "left", buttons: 1, x: source.x + dragThresholdPx * 2, y: source.y });
      })(),
    ]);
    await browser("wait", ".ticket-card.dragging");
    assert.ok(Array.isArray(nativeDrag.data.items) && nativeDrag.data.items.length > 0, "Drag data must come from Chromium's native source");
    assert.ok(nativeDrag.data.items.every((item) => item.data === String(ticket.id)), "Transferable drag data should contain only the ticket ID, not ticket text");
    await nativeDrag.send("Input.dispatchDragEvent", { type: "dragEnter", x: target.x, y: target.y, data: nativeDrag.data });
    await nativeDrag.send("Input.dispatchDragEvent", { type: "dragOver", x: target.x, y: target.y, data: nativeDrag.data });
    await browser("wait", ".column.drop-target");
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "board-drag-active.png"));
    }
    await browser("eval", "window.fetch = window.originalMetadataFetch; window.releaseMetadataRequest(); true");
    const authoritative = await request(server.origin, path, "PATCH", { status: "Review", title: "Changed while dragging" }, ticket.version);
    // Holding across a poll interval proves the snapshot version is not silently rebased mid-gesture.
    const liveCycleWaitMs = 3500;
    await delay(liveCycleWaitMs);
    assert.match(await browser("eval", `(() => {
      if (!document.querySelector('.column[aria-label="Queue"] .ticket-card.dragging')) throw new Error('Live polling replaced the native drag source');
      return 'PASS';
    })()`), /PASS/);
    await nativeDrag.send("Input.dispatchDragEvent", { type: "drop", x: target.x, y: target.y, data: nativeDrag.data });
    await nativeDrag.send("Input.dispatchMouseEvent", { type: "mouseReleased", button: "left", buttons: 0, clickCount: 1, x: target.x, y: target.y });
    await nativeDrag.send("Input.setInterceptDrags", { enabled: false });
    nativeDrag.close();
    nativeDrag = undefined;
    await browser("wait", "--fn", "document.getElementById('notification').textContent.includes('Changed since') && document.querySelector('.column[aria-label=\"Review\"] .ticket-card') !== null && document.querySelector('.ticket-card')?.draggable === true");
    assert.deepEqual(await request(server.origin, path), authoritative, "Stale drop must not overwrite a newer ticket");
    assert.match(await browser("eval", "window.safetyDragTrusted === true && window.safetyDropTrusted === true"), /true/);
    await browser("set", "offline", "on");
    await browser("drag", ".ticket-card", '.column[aria-label="Building"]');
    await browser("wait", "--fn", "document.getElementById('notification').textContent.includes('Reload to check') && !document.querySelector('.ticket-card').disabled");
    assert.deepEqual(await request(server.origin, path), authoritative, "Offline dragging must not move the ticket client-side only");
    assert.match(await browser("eval", `(() => {
      if (!document.querySelector('.column[aria-label="Review"] .ticket-card')) throw new Error('Failed drop left the card in the wrong column');
      if (document.querySelector('.dragging,.drop-target')) throw new Error('Failed drop left drag styling active');
      return 'PASS';
    })()`), /PASS/);
    await browser("set", "offline", "off");
    await browser("drag", ".ticket-card", '.column[aria-label="Queue"]');
    await browser("wait", "--fn", "document.querySelector('.column[aria-label=\"Queue\"] .ticket-card') !== null && document.querySelector('.ticket-card')?.draggable === true");
    const recovered = await request(server.origin, path);
    assert.equal(recovered.status, "Queue");
    assert.equal(recovered.version, authoritative.version + 1);
    await browser("eval", `window.originalMoveFetch = window.fetch; window.releaseMoveRequest = null;
      window.fetch = (input, options) => input === ${JSON.stringify(path)} && options?.method === 'PATCH'
        ? new Promise((resolve, reject) => { window.releaseMoveRequest = () => window.originalMoveFetch(input, options).then(resolve, reject); })
        : window.originalMoveFetch(input, options); true`);
    await browser("drag", ".ticket-card", '.column[aria-label="Building"]');
    await browser("wait", "--fn", "window.releaseMoveRequest !== null");
    await browser("click", ".project-link:nth-child(2)");
    await browser("wait", "--fn", `location.pathname === '/projects/${other.id}'`);
    await browser("eval", "window.fetch = window.originalMoveFetch; window.releaseMoveRequest(); true");
    await browser("wait", "--fn", "document.querySelector('.ticket-card')?.draggable === true");
    const completed = await request(server.origin, path);
    assert.equal(completed.status, "Building");
    assert.equal(completed.version, recovered.version + 1, "Move must commit exactly once after navigation");
    assert.deepEqual(await request(server.origin, `/api/projects/${other.id}/tickets/${otherTicket.id}`), otherTicket);
    assert.match(await browser("eval", `(() => {
      if (location.pathname !== '/projects/${other.id}' || document.getElementById('project-name').textContent !== 'Other board') throw new Error('Move completion retargeted project navigation');
      const cards = document.querySelectorAll('.ticket-card');
      if (cards.length !== 1 || cards[0].dataset.ticketId !== '${otherTicket.id}') throw new Error('Old project ticket leaked into the new board');
      return 'PASS';
    })()`), /PASS/);
  } finally {
    nativeDrag?.close();
    await browser("mouse", "up").catch(() => console.error("Disposable drag pointer cleanup unavailable"));
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("board scrolling: fixed shell, independent columns, short screens, list scrolling, and drag after scroll", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-board-scroll-"));
  const session = `docket-scroll-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Scrollable board", key: "SCROLL", statuses: ["Queue", "Building", "Review", "Verify", "Done"] });
    const ticketCount = 26;
    for (let i = 0; i < ticketCount; i++) {
      await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: `Ticket ${i + 1}: keep long boards within the available screen space`, status: i < 18 ? "Queue" : "Building" });
    }
    await browser("set", "viewport", "1440", "900");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", "--fn", `document.querySelectorAll('.ticket-card').length === ${ticketCount} && document.getElementById('content').getAttribute('aria-busy') === 'false'`);
    assert.match(await browser("eval", `(() => {
      if (document.scrollingElement.scrollHeight > innerHeight + 1) throw new Error('Tall ticket columns must not grow the document beyond the viewport');
      return 'PASS';
    })()`), /PASS/);
    const viewports = [[1440, 900], [850, 700], [390, 844], [390, 600]];
    for (const [width, height] of viewports) {
      await browser("set", "viewport", String(width), String(height));
      assert.match(await browser("eval", `(() => {
        const root = document.scrollingElement;
        const board = document.getElementById('content');
        const source = document.querySelector('.column[aria-label="Queue"] .column-tickets');
        const target = document.querySelector('.column[aria-label="Building"] .column-tickets');
        if (root.scrollHeight > innerHeight + 1 || root.scrollWidth > innerWidth + 1) throw new Error('Page overflow at ${width}x${height}');
        if (source.clientHeight <= 0 || source.scrollHeight <= source.clientHeight) throw new Error('Ticket column must have a bounded scroll area');
        if (board.getBoundingClientRect().bottom > innerHeight) throw new Error('Board extends below screen');
        source.scrollTop = 0; target.scrollTop = 0; board.scrollLeft = 0;
        window.scrollHeaderTop = document.querySelector('.header').getBoundingClientRect().top;
        window.scrollHeadingTop = document.querySelector('.column-heading').getBoundingClientRect().top;
        return 'PASS';
      })()`), /PASS/);
      await browser("scroll", "down", "500", "--selector", '.column[aria-label="Queue"] .column-tickets');
      await browser("wait", "--fn", "document.querySelector('.column[aria-label=\"Queue\"] .column-tickets').scrollTop > 0");
      assert.match(await browser("eval", `(() => {
        if (document.scrollingElement.scrollTop !== 0) throw new Error('Column scrolling moved the page');
        if (document.querySelector('.column[aria-label="Building"] .column-tickets').scrollTop !== 0) throw new Error('Neighbor column scrolled with source');
        if (document.querySelector('.header').getBoundingClientRect().top !== window.scrollHeaderTop || document.querySelector('.column-heading').getBoundingClientRect().top !== window.scrollHeadingTop) throw new Error('Page or status heading moved');
        const source = document.querySelector('.column[aria-label="Queue"] .column-tickets');
        source.focus();
        return 'PASS';
      })()`), /PASS/);
      await browser("press", "End");
      await browser("wait", "--fn", "(() => { const source = document.querySelector('.column[aria-label=\"Queue\"] .column-tickets'); return source.lastElementChild.getBoundingClientRect().bottom <= source.getBoundingClientRect().bottom + 1; })()");
      assert.match(await browser("eval", `(() => {
        const board = document.getElementById('content');
        if (board.scrollWidth > board.clientWidth) {
          board.scrollLeft = board.scrollWidth;
          const last = document.querySelector('.column[aria-label="Done"]').getBoundingClientRect();
          if (last.right > board.getBoundingClientRect().right + 1 || last.left < board.getBoundingClientRect().left) throw new Error('Last status column is unreachable');
        }
        if (document.scrollingElement.scrollTop !== 0 || document.scrollingElement.scrollLeft !== 0) throw new Error('Keyboard or horizontal scrolling moved the document');
        board.scrollLeft = 0;
        document.querySelector('.column[aria-label="Queue"] .column-tickets').scrollTop = 0;
        return 'PASS';
      })()`), /PASS/);
      if (process.env.DOCKET_SCREENSHOTS) {
        await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
        await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `board-scroll-${width}-${height}.png`));
      }
    }
    await browser("set", "viewport", "1440", "900");
    await browser("eval", "window.scrollHeaderTop = document.querySelector('.header').getBoundingClientRect().top; true");
    await browser("scroll", "down", "400", "--selector", '.column[aria-label="Queue"] .column-tickets');
    const visible = JSON.parse(await browser("eval", `(() => {
      const source = document.querySelector('.column[aria-label="Queue"] .column-tickets');
      const bounds = source.getBoundingClientRect();
      const card = [...source.querySelectorAll('.ticket-card')].find(element => { const position = element.getBoundingClientRect(); return position.top >= bounds.top && position.bottom <= bounds.bottom; });
      if (!card) throw new Error('No fully visible card after scrolling');
      return Number(card.dataset.ticketId);
    })()`, "--json"));
    assert.equal(visible.success, true);
    assert.ok(Number.isSafeInteger(visible.data.result) && visible.data.result > 0);
    await browser("drag", `[data-ticket-id="${visible.data.result}"]`, '.column[aria-label="Review"]');
    await browser("wait", "--fn", "document.querySelector('.column[aria-label=\"Review\"] .ticket-card') !== null && document.getElementById('content').getAttribute('aria-busy') === 'false'");
    assert.equal((await request(server.origin, `/api/projects/${project.id}/tickets/${visible.data.result}`)).status, "Review");
    assert.match(await browser("eval", "document.querySelector('.column[aria-label=\"Queue\"] .column-tickets').scrollTop > 0 && document.scrollingElement.scrollTop === 0"), /true/);
    await browser("click", "#list-view");
    await browser("scroll", "down", "500", "--selector", "#content");
    await browser("wait", "--fn", "document.getElementById('content').scrollTop > 0");
    assert.match(await browser("eval", "document.scrollingElement.scrollTop === 0 && document.querySelector('.header').getBoundingClientRect().top === window.scrollHeaderTop"), /true/);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("subtickets: one level, main-board visibility, parent navigation, live children, and independent archiving", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-subtickets-"));
  const session = `docket-subtickets-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Subticket board", key: "TREE" });
    const parent = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Ship the feature", description: "Parent context", assignee: "Owner" });
    const parentPath = `/api/projects/${project.id}/tickets/${parent.id}`;
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", ".ticket-card");
    await browser("click", `[data-ticket-id="${parent.id}"]`);
    // The dialog is taller than the viewport, so scroll the action into view before clicking.
    await browser("eval", "document.getElementById('add-subticket').scrollIntoView({block:'center'}); true");
    await browser("click", "#add-subticket");
    await browser("wait", "#ticket-parent");
    assert.match(await browser("eval", "document.getElementById('ticket-parent').textContent"), new RegExp(`TREE-${parent.id}`));
    await browser("fill", "#ticket-title", "Implement the detail");
    await browser("fill", "#ticket-assignee", "Morgan");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('ticket-dialog').open && document.querySelectorAll('.ticket-card').length === 2");
    const page = await request(server.origin, `/api/projects/${project.id}/tickets?parent_id=${parent.id}`);
    assert.equal(page.items.length, 1);
    const child = page.items[0];
    assert.equal(child.parent_id, parent.id);
    assert.equal(child.assignee, "Morgan");
    assert.deepEqual(await request(server.origin, parentPath), parent, "Creating a subticket must not rewrite its parent");
    assert.match(await browser("eval", `document.querySelector('[data-ticket-id="${child.id}"] .card-parent').textContent`), new RegExp(`TREE-${parent.id}`));
    await browser("drag", `[data-ticket-id="${child.id}"]`, '.column[aria-label="In Progress"]');
    await browser("wait", "--fn", `document.querySelector('.column[aria-label="In Progress"] [data-ticket-id="${child.id}"]') !== null && document.getElementById('content').getAttribute('aria-busy') === 'false'`);
    const moved = await request(server.origin, `/api/projects/${project.id}/tickets/${child.id}`);
    assert.equal(moved.status, "In Progress");
    assert.equal(moved.parent_id, parent.id);
    assert.deepEqual(await request(server.origin, parentPath), parent);
    await browser("click", "#list-view");
    assert.match(await browser("eval", "document.querySelector('.list-table .card-parent').textContent"), new RegExp(`TREE-${parent.id}`));
    await browser("click", "#board-view");
    await browser("click", `[data-ticket-id="${child.id}"]`);
    assert.match(await browser("eval", "document.getElementById('add-subticket') === null && document.getElementById('ticket-parent') !== null"), /true/);
    await browser("click", "#ticket-parent");
    await browser("wait", "--fn", `document.getElementById('ticket-reference').textContent === 'TREE-${parent.id}' && document.querySelectorAll('.subticket-row').length === 1`);
    await browser("eval", "document.getElementById('description-preview').scrollIntoView({block:'center'}); true");
    await browser("click", "#edit-description");
    await browser("fill", "#ticket-description", "Keep this unsaved parent draft");
    await browser("fill", "#comment-body", "Keep this unsent parent comment");
    const second = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Another independent detail", parent_id: parent.id });
    await browser("wait", "--fn", "document.querySelectorAll('.subticket-row').length === 2");
    assert.match(await browser("eval", "document.getElementById('ticket-description').value === 'Keep this unsaved parent draft' && document.getElementById('comment-body').value === 'Keep this unsent parent comment'"), /true/);
    await browser("fill", "#ticket-description", parent.description);
    await browser("fill", "#comment-body", "");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    await request(server.origin, `/api/projects/${project.id}/tickets/${child.id}`, "PATCH", { archived: true }, moved.version);
    await browser("wait", "--fn", `document.querySelectorAll('.subticket-row').length === 1 && document.querySelector('.subticket-row').dataset.subticketId === '${second.id}'`);
    await browser("click", "#archived-subtickets");
    await browser("wait", "--fn", `document.querySelector('.subticket-row')?.dataset.subticketId === '${child.id}'`);
    assert.match(await browser("eval", "document.querySelector('.subticket-row').textContent"), /Archived/);
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "subtickets-desktop.png"));
      await browser("set", "viewport", "390", "844");
      await browser("eval", "document.getElementById('subtickets').scrollIntoView(); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "subtickets-phone.png"));
      assert.match(await browser("eval", "document.getElementById('ticket-dialog').scrollWidth <= document.getElementById('ticket-dialog').clientWidth"), /true/);
    }
    await browser("click", ".subticket-row");
    await browser("wait", "--fn", `document.getElementById('ticket-reference').textContent === 'TREE-${child.id}'`);
    assert.match(await browser("eval", "!document.getElementById('ticket-archived-banner').hidden && document.getElementById('add-subticket') === null"), /true/);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("form focus: white highlights, padded controls, neutral compact frames, keyboard focus, and readable selection", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-form-focus-"));
  const session = `docket-form-focus-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  const focus = async (selector) => {
    // The label field above the description grows with project labels, so the preview can
    // start under the pinned footer; scroll it into view like every other field.
    if (selector === "#ticket-description" && /true/.test(await browser("eval", "document.getElementById('ticket-description').hidden"))) {
      await browser("eval", "document.getElementById('edit-description').scrollIntoView({block:'center'}); true");
      await browser("click", "#edit-description");
    }
    await browser("eval", `document.querySelector(${JSON.stringify(selector)}).scrollIntoView({block:'center'}); true`);
    await browser("click", selector);
    assert.match(await browser("eval", `document.activeElement === document.querySelector(${JSON.stringify(selector)})`), /true/);
  };
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Form focus review", key: "FOCUS" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Comfortable field spacing", description: "Inspect focus and selection without saving this fixture.", assignee: "Review fixture" });
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", ".ticket-card");
    await browser("click", ".ticket-card");
    await focus("#ticket-title");
    assert.match(await browser("eval", `(() => {
      if (getComputedStyle(document.getElementById('ticket-title')).outlineColor !== 'rgb(255, 255, 255)') throw new Error('Text field focus must be white, not pink/purple');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#close-ticket");
    for (const [width, height] of [[1440, 1000], [390, 844], [390, 600]]) {
      await browser("set", "viewport", String(width), String(height));
      await browser("click", ".ticket-card");
      for (const selector of ["#ticket-title", "#ticket-assignee", "#ticket-description", "#comment-body"]) {
        await focus(selector);
        assert.match(await browser("eval", `(() => {
          const field = document.querySelector(${JSON.stringify(selector)});
          const style = getComputedStyle(field);
          if (style.outlineColor !== 'rgb(255, 255, 255)' || style.outlineStyle !== 'solid' || style.outlineOffset !== '2px') throw new Error('Inconsistent field focus');
          if (style.paddingTop !== '10px' || style.paddingBottom !== '10px' || style.paddingLeft !== '12px' || style.paddingRight !== '12px') throw new Error('Text fields need comfortable, consistent internal padding');
          const selection = getComputedStyle(field, '::selection');
          if (selection.backgroundColor !== 'rgb(255, 255, 255)' || selection.color !== 'rgb(16, 16, 17)') throw new Error('Selection must have white background and dark text');
          const dialog = document.getElementById('ticket-dialog');
          const bounds = field.getBoundingClientRect(), frame = dialog.getBoundingClientRect();
          if (bounds.left - 3 < frame.left || bounds.right + 3 > frame.right || dialog.scrollWidth > dialog.clientWidth) throw new Error('Focus frame is clipped or causes horizontal overflow');
          return 'PASS';
        })()`), /PASS/);
      }
      await focus("#ticket-title");
      await browser("press", "Control+a");
      assert.match(await browser("eval", "document.getElementById('ticket-title').selectionStart === 0 && document.getElementById('ticket-title').selectionEnd === document.getElementById('ticket-title').value.length"), /true/);
      if (process.env.DOCKET_SCREENSHOTS) {
        await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
        await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `form-title-selection-${width}-${height}.png`));
      }
      await browser("press", "Tab");
      assert.match(await browser("eval", "document.activeElement.id === 'ticket-status' && getComputedStyle(document.activeElement).outlineColor === 'rgb(255, 255, 255)' && getComputedStyle(document.activeElement).paddingLeft === '12px'"), /true/);
      await browser("press", "Shift+Tab");
      await browser("press", "Shift+Tab");
      assert.match(await browser("eval", "document.activeElement.id === 'close-ticket' && document.activeElement.matches(':focus-visible') && getComputedStyle(document.activeElement).outlineColor === 'rgb(255, 255, 255)'"), /true/);
      await browser("click", "#close-ticket");
      await focus("#search");
      assert.match(await browser("eval", `(() => {
        const field = document.getElementById('search'), frame = field.closest('.search-label');
        const style = getComputedStyle(frame), bounds = frame.getBoundingClientRect();
        if (style.borderColor !== 'rgb(255, 255, 255)' || style.paddingLeft !== '10px' || style.paddingRight !== '10px') throw new Error('Search needs one padded white frame around icon and text');
        if (getComputedStyle(field).outlineStyle !== 'none') throw new Error('Search has duplicate focus frames');
        if (bounds.left < 0 || bounds.right > innerWidth) throw new Error('Search frame overflows on narrow screens');
        return 'PASS';
      })()`), /PASS/);
      if (process.env.DOCKET_SCREENSHOTS) await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `form-search-focus-${width}-${height}.png`));
      await browser("click", "#project-settings");
      await browser("click", "#settings-nav-general");
      await focus("#project-title");
      assert.match(await browser("eval", "getComputedStyle(document.activeElement).outlineColor === 'rgb(255, 255, 255)' && getComputedStyle(document.activeElement).paddingLeft === '12px'"), /true/);
      await browser("click", "#settings-nav-statuses");
      await focus(".status-row:nth-child(1) .status-name");
      await browser("wait", "--fn", "getComputedStyle(document.activeElement.closest('.status-row')).borderColor === 'rgb(255, 255, 255)'");
      assert.match(await browser("eval", `(() => {
        const input = document.activeElement, row = input.closest('.status-row');
        if (getComputedStyle(input).outlineStyle !== 'none' || getComputedStyle(input).paddingLeft !== '8px') throw new Error('Workflow input is cramped or has a duplicate outline');
        if (getComputedStyle(row).borderColor !== 'rgb(255, 255, 255)' || getComputedStyle(row).backgroundColor !== 'rgb(29, 29, 31)') throw new Error('Workflow focus needs a neutral background and white frame');
        const dialog = document.getElementById('project-dialog');
        if (dialog.scrollWidth > dialog.clientWidth) throw new Error('Padded workflow overflows phone dialog');
        return 'PASS';
      })()`), /PASS/);
      if (process.env.DOCKET_SCREENSHOTS) await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `form-status-focus-${width}-${height}.png`));
      await browser("click", "#cancel-project");
    }
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-statuses");
    await browser("fill", ".status-row:nth-child(1) .status-name", "In Progress");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "document.querySelector('.status-row.status-invalid') !== null && getComputedStyle(document.querySelector('.status-row.status-invalid')).borderColor === 'rgb(165, 108, 120)'");
    assert.match(await browser("eval", "getComputedStyle(document.querySelector('.status-row.status-invalid')).borderColor === 'rgb(165, 108, 120)' && getComputedStyle(document.getElementById('status-error')).color === 'rgb(244, 161, 161)'"), /true/);
    await browser("click", "#cancel-project");
    await browser("click", "#add-project");
    for (const selector of ["#project-title", "#project-key"]) {
      await focus(selector);
      assert.match(await browser("eval", "getComputedStyle(document.activeElement).outlineColor === 'rgb(255, 255, 255)' && getComputedStyle(document.activeElement).paddingLeft === '12px'"), /true/);
    }
    await browser("click", "#cancel-project");
    assert.deepEqual(await request(server.origin, `/api/projects/${project.id}`), project, "Focus/validation checks must not save project changes");
    assert.deepEqual(await request(server.origin, `/api/projects/${project.id}/tickets/${ticket.id}`), ticket, "Focus/selection checks must not modify ticket data");
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("Queue identity: shared sidebar/favicon asset, crisp small sizes, responsive layout, and accessible home link", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-queue-logo-"));
  const session = `docket-queue-logo-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Logo fixture", key: "LOGO" });
    await browser("open", `${server.origin}/projects/${project.id}`);
    assert.match(await browser("eval", `(async () => {
      const mark = document.querySelector('img.brand-mark');
      if (!mark) throw new Error('Queue sidebar logo must be a vector image, not the old italic letter');
      const sidebar = document.querySelector('.sidebar');
      if (sidebar.querySelector('.sidebar-bottom, .connection-dot') || /Private workspace|No authentication/.test(sidebar.textContent)) throw new Error('Removed workspace footer must not remain in the sidebar');
      await mark.decode();
      const favicon = document.querySelector('link[rel="icon"]');
      if (!favicon || mark.currentSrc !== favicon.href) throw new Error('Sidebar and favicon must use the same canonical asset');
      if (mark.alt !== '' || mark.getAttribute('aria-hidden') !== 'true') throw new Error('Decorative logo must not duplicate the link label');
      const link = mark.closest('a');
      if (link.getAttribute('aria-label') !== 'Docket home' || link.getAttribute('href') !== '/') throw new Error('Accessible home navigation changed');
      const response = await fetch(favicon.href);
      if (!response.ok || !response.headers.get('Content-Type').includes('image/svg+xml')) throw new Error('Bundled SVG asset was not served correctly');
      const source = await response.text();
      const asset = new DOMParser().parseFromString(source, 'image/svg+xml');
      if (asset.querySelector('parsererror, text, script, style, foreignObject, image, use')) throw new Error('Logo must be self-contained geometry without fonts, scripts, or external resources');
      for (const size of [16, 32]) {
        const canvas = document.createElement('canvas');
        canvas.width = size; canvas.height = size;
        const context = canvas.getContext('2d');
        if (!context) throw new Error('Canvas unavailable for real SVG rasterization');
        context.drawImage(mark, 0, 0, size, size);
        const pixel = (x, y) => [...context.getImageData(x, y, 1, 1).data];
        const sample = size === 16 ? { x:14, bands:[3,8,13], gaps:[5,10] } : { x:27, bands:[6,16,26], gaps:[11,21] };
        for (const y of sample.bands) {
          const [red,green,blue,alpha] = pixel(sample.x,y);
          if (red<230 || green<230 || blue<230 || alpha!==255) throw new Error('One of the three ticket bands disappeared at '+size+'px');
        }
        for (const y of sample.gaps) {
          const [red,green,blue,alpha] = pixel(sample.x,y);
          if (red>30 || green>30 || blue>30 || alpha!==255) throw new Error('Ticket bands merge at '+size+'px');
        }
      }
      return 'PASS';
    })()`), /PASS/);
    for (const [width,height] of [[1440,1000],[390,844]]) {
      await browser("set", "viewport", String(width), String(height));
      assert.match(await browser("eval", `(() => {
        const mark = document.querySelector('.brand-mark').getBoundingClientRect();
        if (mark.width!==26 || mark.height!==26 || mark.left<0 || mark.right>innerWidth) throw new Error('Logo size or clipping regression');
        if (document.documentElement.scrollWidth>innerWidth) throw new Error('Brand causes page overflow');
        return 'PASS';
      })()`), /PASS/);
      if (process.env.DOCKET_SCREENSHOTS) {
        await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
        await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `queue-brand-${width}.png`));
      }
    }
    await browser("press", "Tab");
    assert.match(await browser("eval", "document.activeElement.matches('a.brand') && document.activeElement.matches(':focus-visible')"), /true/);
    await browser("press", "Enter");
    await browser("wait", "--fn", `location.pathname === '/projects/${project.id}' && document.getElementById('project-name').textContent === 'Logo fixture'`);
    assert.deepEqual(await request(server.origin, `/api/projects/${project.id}`), project, "Logo navigation must settle on the active project without modifying data");
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("home navigation skips archived defaults, preserves archived deep links, and welcomes when no active projects remain", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-home-archive-"));
  const session = `docket-home-archive-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    await browser("open", server.origin);
    await browser("wait", "--load", "networkidle");
    assert.match(await browser("eval", "location.pathname === '/' && !document.getElementById('welcome').hidden"), /true/, "An empty workspace must show welcome");
    const first = await request(server.origin, "/api/projects", "POST", { name: "Archived first project", key: "OLD" });
    const archived = await request(server.origin, `/api/projects/${first.id}`, "PATCH", { archived:true }, first.version);
    const active = await request(server.origin, "/api/projects", "POST", { name: "Active project", key: "ACTIVE" });
    await browser("open", server.origin);
    await browser("wait", "--fn", "document.querySelector('.column') !== null");
    assert.match(await browser("eval", `(() => {
      if (location.pathname !== '/projects/${active.id}' || document.getElementById('project-name').textContent !== 'Active project') throw new Error('Home selected an archived project instead of the first active project');
      if (!document.getElementById('archived-banner').hidden || document.getElementById('active-projects').getAttribute('aria-pressed') !== 'true') throw new Error('Home must show active project scope');
      return 'PASS';
    })()`), /PASS/);
    await browser("open", `${server.origin}/projects/${archived.id}`);
    await browser("wait", "--fn", "!document.getElementById('archived-banner').hidden");
    assert.match(await browser("eval", `location.pathname === '/projects/${archived.id}' && document.getElementById('project-name').textContent === 'Archived first project'`), /true/);
    await browser("click", "a.brand");
    await browser("wait", "--fn", `document.querySelector('.column') !== null && location.pathname === '/projects/${active.id}'`);
    assert.match(await browser("eval", "document.getElementById('project-name').textContent === 'Active project' && document.getElementById('archived-banner').hidden"), /true/);
    const archivedSecond = await request(server.origin, `/api/projects/${active.id}`, "PATCH", { archived:true }, active.version);
    await browser("open", `${server.origin}/projects/${archived.id}`);
    await browser("wait", "--fn", "!document.getElementById('archived-banner').hidden");
    await browser("click", "a.brand");
    await browser("wait", "--fn", "document.querySelector('#archived-projects span')?.textContent === '2' && document.getElementById('content').getAttribute('aria-busy') === 'false'");
    await browser("wait", "--load", "networkidle");
    assert.match(await browser("eval", `(() => {
      if (location.pathname!=='/' || document.getElementById('welcome').hidden || document.getElementById('project-name').textContent!=='Overview') throw new Error('All-archived workspace must remain on welcome instead of redirecting');
      if (!document.getElementById('archived-banner').hidden || !document.getElementById('content').hidden) throw new Error('Archived board leaked into welcome');
      return 'PASS';
    })()`), /PASS/);
    await browser("click", "#archived-projects");
    await browser("wait", "--fn", "document.querySelectorAll('.project-link').length === 2");
    await browser("click", ".project-link");
    await browser("wait", "--fn", `location.pathname === '/projects/${archived.id}' && !document.getElementById('archived-banner').hidden`);
    assert.deepEqual(await request(server.origin, `/api/projects/${first.id}`), archived);
    assert.deepEqual(await request(server.origin, `/api/projects/${active.id}`), archivedSecond);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("workflow rows: whole-row mouse/touch drag, keyboard order, cancellation, scrolling, and explicit save", { timeout: 90000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-status-drag-"));
  const session = `docket-status-drag-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  let pointer;
  const dragSettleMs = 50;
  const evaluate = async expression => {
    const response = JSON.parse(await browser("eval", expression, "--json"));
    assert.equal(response.success, true);
    return response.data.result;
  };
  const point = async (selector, bottom = false) => evaluate(`(() => {
    const bounds = document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect();
    return {x: bounds.left + bounds.width / 2, y: ${bottom ? "bounds.bottom - 3" : "bounds.top + bounds.height / 2"}};
  })()`);
  const order = () => evaluate("[...document.querySelectorAll('.status-name')].map(input => input.value)");
  const begin = async source => {
    await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", ...source });
    await pointer.send("Input.dispatchMouseEvent", { type: "mousePressed", button: "left", buttons: 1, clickCount: 1, ...source });
    await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", buttons: 1, x: source.x, y: source.y + 12 });
    await browser("wait", ".status-dragging");
  };
  const release = async target => {
    await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", buttons: 1, ...target });
    await delay(dragSettleMs);
    await pointer.send("Input.dispatchMouseEvent", { type: "mouseReleased", button: "left", buttons: 0, clickCount: 1, ...target });
    await browser("wait", "--fn", "!document.querySelector('.status-dragging')");
  };
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Status ordering", key: "ORDER", statuses: ["Queue", "Build", "Review", "Done"] });
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-statuses");
    assert.equal(await evaluate("document.querySelectorAll('.status-up,.status-down').length"), 0, "Arrow buttons must be replaced, not supplemented");
    await browser("fill", ".status-row:first-child .status-name", "Ideas");
    pointer = await connectNativeDrag(server.origin, browser);
    await browser("eval", "document.addEventListener('pointerdown', event => { window.statusPointerTrusted = event.isTrusted; }, true); true");
    await begin(await point(".status-row:first-child .status-name"));
    assert.equal(await evaluate("window.statusPointerTrusted"), true);
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "workflow-row-drag-desktop-active.png"));
    }
    assert.equal(await evaluate("document.getElementById('save-project').disabled"), true);
    await browser("press", "Escape");
    await release(await point(".status-row:last-child"));
    assert.deepEqual(await order(), ["Ideas", "Build", "Review", "Done"]);
    assert.equal(await evaluate("document.getElementById('project-dialog').open"), true);
    await begin(await point(".status-row:first-child .status-name"));
    await release(await point("#project-dialog-title"));
    assert.deepEqual(await order(), ["Ideas", "Build", "Review", "Done"]);
    await begin(await point(".status-row:first-child .status-name"));
    await release(await point(".status-row:last-child", true));
    assert.deepEqual(await order(), ["Build", "Review", "Done", "Ideas"]);
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}`)).statuses, project.statuses, "Drag must not save automatically");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open");
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}`)).statuses, ["Build", "Review", "Done", "Ideas"]);
    await browser("set", "viewport", "390", "844");
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-statuses");
    // The settings body scrolls; bring the status list into view before measuring touch points.
    await browser("eval", "document.getElementById('workflow-statuses').scrollIntoView({block:'center'}); true");
    await pointer.send("Emulation.setTouchEmulationEnabled", { enabled: true });
    const tap = await point(".status-row:first-child .status-name");
    await pointer.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ ...tap, id: 1 }] });
    await pointer.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    assert.equal(await evaluate("document.activeElement.classList.contains('status-name') && !document.querySelector('.status-dragging')"), true, "A quick tap must still edit the name");
    const source = await point(".status-row:last-child .status-name");
    const target = await point(".status-row:first-child");
    await pointer.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ ...source, id: 1 }] });
    await browser("wait", ".status-dragging");
    await pointer.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ ...target, y: target.y - 12, id: 1 }] });
    await delay(dragSettleMs);
    await pointer.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    await browser("wait", "--fn", "!document.querySelector('.status-dragging')");
    assert.deepEqual(await order(), ["Ideas", "Build", "Review", "Done"]);
    await pointer.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ ...target, id: 1 }] });
    await browser("wait", ".status-dragging");
    await pointer.send("Input.dispatchTouchEvent", { type: "touchCancel", touchPoints: [] });
    assert.equal(await evaluate("!document.querySelector('.status-dragging') && !document.getElementById('save-project').disabled"), true);
    assert.deepEqual(await order(), ["Ideas", "Build", "Review", "Done"]);
    await pointer.send("Emulation.setTouchEmulationEnabled", { enabled: false });
    await browser("eval", "document.querySelector('.status-name').focus(); true");
    await browser("press", "Alt+ArrowDown");
    assert.deepEqual(await order(), ["Build", "Ideas", "Review", "Done"]);
    for (let i = 0; i < 8; i++) {
      await browser("eval", "document.getElementById('add-status').scrollIntoView({block:'center'}); true");
      await browser("click", "#add-status");
      await browser("fill", ".status-row:last-child .status-name", `Stage ${i + 1}`);
    }
    await browser("eval", "document.getElementById('workflow-statuses').scrollIntoView({block:'center'}); document.getElementById('workflow-statuses').scrollTop = 0; true");
    const scrollHeight = await evaluate("document.getElementById('workflow-statuses').scrollHeight");
    await begin(await point(".status-row:first-child .status-order"));
    const edge = await point("#workflow-statuses", true);
    await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", buttons: 1, ...edge });
    await browser("wait", "--fn", "(() => { const list = document.getElementById('workflow-statuses'); return list.scrollTop + list.clientHeight >= list.scrollHeight - 2; })()");
    assert.equal(await evaluate("document.getElementById('workflow-statuses').scrollHeight"), scrollHeight, "Dragging must not enlarge its own scroll range");
    await release(edge);
    assert.equal((await order()).at(-1), "Build");
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "workflow-row-drag-phone.png"));
    }
    await browser("click", "#cancel-project");
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}`)).statuses, ["Build", "Review", "Done", "Ideas"]);
    await browser("click", "#add-project");
    await browser("fill", "#project-title", "Drag creation");
    await browser("fill", "#project-key", "CREATE");
    await browser("click", "#workflow-toggle");
    await browser("eval", "document.getElementById('workflow-statuses').scrollIntoView({block:'center'}); true");
    const defaults = await order();
    await begin(await point(".status-row:first-child .status-name"));
    await release(await point(".status-row:last-child", true));
    assert.deepEqual(await order(), [...defaults.slice(1), defaults[0]]);
    await browser("click", "#save-project");
    await browser("wait", "--fn", "location.pathname === '/projects/2' && !document.getElementById('project-dialog').open");
    assert.deepEqual((await request(server.origin, "/api/projects/2")).statuses, [...defaults.slice(1), defaults[0]]);
  } finally {
    pointer?.close();
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("ticket editor: pinned chrome, safe focus-to-edit Markdown, preserved drafts and Unicode comment limits", { timeout: 120000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-ticket-editor-"));
  const session = `docket-ticket-editor-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Editor review", key: "EDITOR" });
    const description = '# Delivery\n\n**Readable Markdown**\n\n' + Array.from({length: 60}, (_, i) => `- Acceptance item ${i}`).join('\n') + '\n\n```text\n' + 'long-code-'.repeat(100) + '\n```\n\n<script>window.untrustedExecuted=true</script>\n![blocked](/never-load.png)\n[blocked](javascript:alert(1))';
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Persistent ticket controls", description });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await browser("set", "viewport", "1440", "900");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("wait", ".ticket-card");
    await browser("click", ".ticket-card");
    await browser("wait", "--fn", "document.getElementById('ticket-dialog').open");
    assert.match(await browser("eval", "!!document.getElementById('ticket-body') && !!document.querySelector('.ticket-footer')"), /true/, "Ticket needs a separately scrolling body and persistent footer");
    await browser("wait", "#description-preview");
    assert.match(await browser("eval", `(() => {
      const preview = document.getElementById('description-preview');
      if (preview.querySelector('h1')?.textContent !== 'Delivery' || !preview.querySelector('strong')) throw new Error('Markdown did not render');
      if (!document.getElementById('ticket-description').hidden) throw new Error('Existing description must open rendered');
      if (preview.querySelector('script,img,iframe,svg') || preview.querySelector('a[href^="javascript:"]') || window.untrustedExecuted) throw new Error('Unsafe Markdown content became active');
      if (performance.getEntriesByType('resource').some(entry => entry.name.endsWith('/never-load.png'))) throw new Error('Description loaded an unsolicited image');
      if (!document.getElementById('save-ticket').closest('.ticket-footer') || document.getElementById('save-ticket').form?.id !== 'ticket-form') throw new Error('Save action must live in footer and retain form validation');
      return 'PASS';
    })()`), /PASS/);
    for (const [width, height] of [[1440, 900], [390, 600]]) {
      await browser("set", "viewport", String(width), String(height));
      assert.match(await browser("eval", `(async () => {
        const dialog = document.getElementById('ticket-dialog');
        const body = document.getElementById('ticket-body');
        const header = document.querySelector('.ticket-top');
        const footer = document.querySelector('.ticket-footer');
        const top = header.getBoundingClientRect().top, bottom = footer.getBoundingClientRect().bottom;
        if (body.scrollHeight <= body.clientHeight) throw new Error('Fixture must overflow the middle pane');
        for (const position of [0, body.scrollHeight / 2, body.scrollHeight]) {
          body.scrollTop = position;
          await new Promise(resolve => requestAnimationFrame(resolve));
          if (header.getBoundingClientRect().top !== top || footer.getBoundingClientRect().bottom !== bottom) throw new Error('Ticket chrome moved while scrolling');
          const frame = dialog.getBoundingClientRect(), save = document.getElementById('save-ticket').getBoundingClientRect();
          if (save.bottom > frame.bottom || save.top < frame.top || header.getBoundingClientRect().top < frame.top) throw new Error('Pinned actions left the viewport');
          if (body.scrollWidth > body.clientWidth || dialog.scrollWidth > dialog.clientWidth) throw new Error('Markdown overflowed the ticket pane');
        }
        return 'PASS';
      })()`), /PASS/);
      if (process.env.DOCKET_SCREENSHOTS) {
        await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
        await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `ticket-pinned-${width}.png`));
        await browser("eval", "document.getElementById('ticket-body').scrollTop = 0; true");
        await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, `ticket-markdown-${width}.png`));
      }
    }
    await browser("eval", "document.getElementById('ticket-body').scrollTop = 0; true");
    await browser("focus", "#edit-description");
    await browser("wait", "--fn", "!document.getElementById('ticket-description').hidden && document.activeElement.id === 'ticket-description'");
    assert.match(await browser("eval", "document.getElementById('ticket-description').value.startsWith('# Delivery')"), /true/);
    const updated = '# Updated\n\n**Saved Markdown**\n\n```text\n<script>literal</script>\n```';
    await browser("fill", "#ticket-description", updated);
    await browser("fill", "#comment-body", "Unsent discussion draft");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled && document.getElementById('ticket-description').hidden");
    assert.match(await browser("eval", "document.querySelector('#description-preview h1')?.textContent === 'Updated' && document.getElementById('comment-body').value === 'Unsent discussion draft'"), /true/);
    assert.equal((await request(server.origin, path)).description, updated, "API must retain raw Markdown exactly");
    await browser("eval", "document.getElementById('description-preview').scrollIntoView({block:'center'}); true");
    await browser("click", "#edit-description");
    await browser("fill", "#ticket-description", "# Unsaved local Markdown");
    const current = await request(server.origin, path);
    await request(server.origin, path, "PATCH", { description: "# External change" }, current.version);
    await browser("wait", "--fn", "!document.getElementById('reload-ticket').hidden");
    assert.match(await browser("eval", "document.getElementById('ticket-description').value === '# Unsaved local Markdown' && !document.getElementById('ticket-description').hidden && document.getElementById('comment-body').value === 'Unsent discussion draft'"), /true/);
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", "#reload-ticket");
    await browser("wait", "--fn", "document.querySelector('#description-preview h1')?.textContent === 'External change'");
    await browser("fill", "#comment-body", "a".repeat(2001));
    assert.match(await browser("eval", "document.getElementById('post-comment').disabled && document.getElementById('comment-body').value.length === 2001 && document.getElementById('comment-body').getAttribute('aria-invalid') === 'true'"), /true/);
    const comment = "😀".repeat(2000);
    await browser("fill", "#comment-body", comment);
    assert.match(await browser("eval", "!document.getElementById('post-comment').disabled && document.getElementById('comment-counter').textContent.startsWith('2,000 / 2,000')"), /true/);
    await browser("click", "#post-comment");
    await browser("wait", "--fn", "document.getElementById('comment-body').value === '' && !document.getElementById('post-comment').disabled");
    assert.equal((await request(server.origin, path + "/comments")).items[0].body, comment);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("images live in the description: upload, inline render, and orphan cleanup", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-images-"));
  const session = `docket-images-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  const attach = (base64, name, type) => `(() => {
    const bytes = Uint8Array.from(atob(${JSON.stringify(base64)}), character => character.charCodeAt(0));
    const input = document.getElementById('image-input');
    const transfer = new DataTransfer();
    transfer.items.add(new File([bytes], ${JSON.stringify(name)}, { type: ${JSON.stringify(type)} }));
    input.files = transfer.files;
    input.dispatchEvent(new Event('change', { bubbles: true }));
    return 'SENT';
  })()`;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Images", key: "IMG" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Screenshot" });
    const path = `/api/projects/${project.id}/tickets/${ticket.id}`;
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("eval", "window.confirm = () => true; true");
    await browser("click", `[data-ticket-id="${ticket.id}"]`);
    await browser("wait", "--fn", "document.getElementById('add-image') !== null");
    // There is no separate images section: images belong to the description.
    assert.match(await browser("eval", "document.getElementById('attachments') === null ? 'PASS' : 'FAIL'"), /PASS/);
    assert.match(await browser("eval", "document.getElementById('add-image').disabled ? 'FAIL' : 'PASS'"), /PASS/);

    await browser("eval", attach("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=", "shot.png", "image/png"));
    const reference = `![shot.png](/api/projects/${project.id}/tickets/${ticket.id}/attachments/1)`;
    await browser("wait", "--fn", `document.getElementById('ticket-description').value.includes(${JSON.stringify(reference)})`);
    assert.match(await browser("eval", `document.getElementById('ticket-description').selectionStart === ${reference.length} ? 'PASS' : 'FAIL'`), /PASS/, "The reference is inserted at the cursor");
    assert.equal((await request(server.origin, `${path}/attachments`)).items.length, 1);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.querySelector('#description-preview img')?.naturalWidth > 0");
    assert.equal((await request(server.origin, path)).description, reference + "\n");

    // Rejection still happens inline, not in a removed section.
    await browser("click", "#edit-description");
    await browser("eval", attach("bm90IGFuIGltYWdl", "notes.txt", "text/plain"));
    await browser("wait", "--fn", "document.getElementById('attachment-error').textContent.includes('Only PNG, JPEG, or GIF')");
    assert.equal((await request(server.origin, `${path}/attachments`)).items.length, 1, "A rejected file must not be stored");

    // Deleting the bytes leaves the Markdown in place; it degrades to escaped alt text.
    assert.equal((await fetch(`${server.origin}${path}/attachments/1`, { method: "DELETE" })).status, 200);
    await browser("click", "#close-ticket");
    await browser("click", `[data-ticket-id="${ticket.id}"]`);
    await browser("wait", "--fn", "document.getElementById('save-ticket') !== null && !document.getElementById('save-ticket').disabled");
    assert.match(await browser("eval", "document.querySelector('#description-preview img') === null ? 'PASS' : 'FAIL'"), /PASS/, "A deleted image must stop rendering");
    assert.match(await browser("eval", "document.getElementById('description-preview').textContent.includes('shot.png') ? 'PASS' : 'FAIL'"), /PASS/, "The reference stays as text");
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("ticket labels: add the first project label from the ticket dialog", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-label-add-"));
  const session = `docket-label-add-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Fresh", key: "FRESH" });
    const ticket = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Needs a label" });
    assert.deepEqual(project.labels, [], "The fixture must start without project labels");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", `[data-ticket-id="${ticket.id}"]`);
    await browser("wait", "--fn", "document.getElementById('ticket-add-label') !== null");
    assert.match(await browser("eval", `(() => {
      const button = document.getElementById('ticket-add-label');
      if (button.textContent.trim() !== 'Add label') throw new Error('Empty label state must offer an add control: ' + button.textContent.trim());
      if (document.querySelector('#ticket-labels-label').nextElementSibling?.tagName !== 'BUTTON') throw new Error('The add control must replace the empty sentence');
      return 'PASS';
    })()`), /PASS/);
    await browser("eval", "document.getElementById('ticket-add-label').scrollIntoView({block:'center'}); true");
    await browser("click", "#ticket-add-label");
    await browser("fill", "#ticket-label-input", " Review ");
    await browser("click", "#ticket-label-save");
    await browser("wait", "--fn", "document.querySelector('.label-chip.selectable[aria-pressed=\"true\"]')?.textContent.trim() === 'review'");
    const updated = await request(server.origin, `/api/projects/${project.id}`);
    assert.deepEqual(updated.labels, ["review"], "A label added from a ticket becomes project vocabulary");
    assert.match(await browser("eval", "[...document.getElementById('label-filter').options].map(option => option.value).join(',')"), /review/, "The board filter must offer the new label");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    const saved = await request(server.origin, `/api/projects/${project.id}/tickets/${ticket.id}`);
    assert.deepEqual(saved.labels, ["review"], "The new label must be selectable on the ticket immediately");
    assert.equal(saved.version, 2, "Creating the label does not touch the ticket; the save does");
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("eval", "document.getElementById('ticket-labels-label').scrollIntoView({block:'center'}); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "ticket-label-add-1440.png"));
      await browser("set", "viewport", "390", "844");
      await browser("eval", "document.getElementById('ticket-labels-label').scrollIntoView({block:'center'}); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "ticket-label-add-390.png"));
    }
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("ownership: browser-created tickets stay open, scoping locks edits, and the human can reopen", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-owner-"));
  const session = `docket-owner-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  const send = async (path, method, body, headers) => {
    const response = await fetch(server.origin + path, { method, headers: { "Content-Type": "application/json", ...headers }, body: body ? JSON.stringify(body) : undefined });
    return { status: response.status, value: await response.json().catch(() => ({})) };
  };
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Owned", key: "OWN" });
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", "#new-ticket");
    await browser("fill", "#ticket-title", "Filed by the human");
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "document.querySelector('[data-ticket-id]') !== null");
    const listed = await request(server.origin, `/api/projects/${project.id}/tickets`);
    const ticket = listed.items[0];
    assert.equal(ticket.owner_mode, "open", "A ticket filed in the browser must stay editable by agents");
    assert.equal(ticket.owner_session, "");

    await browser("click", `[data-ticket-id="${ticket.id}"]`);
    await browser("wait", "--fn", "document.getElementById('owner-scoped') !== null");
    assert.match(await browser("eval", "document.getElementById('ticket-owner').textContent.trim() === 'Open' ? 'PASS' : 'FAIL: ' + document.getElementById('ticket-owner').textContent"), /PASS/);
    await browser("wait", "--fn", "!document.getElementById('owner-scoped').disabled");
    await browser("click", "#owner-scoped");
    await browser("wait", "--fn", "document.getElementById('ticket-owner').textContent.trim().startsWith('Scoped') || document.getElementById('ticket-error').textContent.length > 0");
    assert.match(await browser("eval", "document.getElementById('ticket-error').textContent.length === 0 ? 'PASS' : document.getElementById('ticket-error').textContent"), /PASS/, "Scoping must not report an error");
    const scoped = await request(server.origin, `/api/projects/${project.id}/tickets/${ticket.id}`);
    assert.equal(scoped.owner_mode, "scoped");
    assert.match(scoped.owner_session, /^ui\//, "Scoping names the browser session");
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("eval", "document.getElementById('ticket-ownership-label').scrollIntoView({block:'center'}); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "ownership-1440.png"));
      await browser("set", "viewport", "390", "844");
      await browser("eval", "document.getElementById('ticket-ownership-label').scrollIntoView({block:'center'}); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "ownership-390.png"));
      await browser("set", "viewport", "1440", "900");
    }
    // Another session cannot edit; its refusal names the owner.
    const foreign = await send(`/api/projects/${project.id}/tickets/${ticket.id}`, "PATCH", { status: "Done" }, { "If-Match": `"${scoped.version}"`, "X-Docket-Session": "pi/intruder" });
    assert.equal(foreign.status, 409);
    assert.match(foreign.value.error, /scoped to ui\//);
    // Comments stay open so a foreign session can still record a note.
    const note = await send(`/api/projects/${project.id}/tickets/${ticket.id}/comments`, "POST", { body: "Reviewed" }, { "If-Match": `"${scoped.version}"`, "X-Docket-Session": "pi/intruder" });
    assert.equal(note.status, 201);
    // The human reopens it, and the other session can edit again. Reopen the dialog first:
    // the external comment moved the version, and ownership edits are version-checked.
    await browser("click", "#close-ticket");
    await browser("click", `[data-ticket-id="${ticket.id}"]`);
    await browser("wait", "--fn", "document.getElementById('owner-open') !== null && !document.getElementById('owner-open').disabled");
    await browser("click", "#owner-open");
    await browser("wait", "--fn", "document.getElementById('ticket-owner').textContent.trim() === 'Open'");
    const reopened = await request(server.origin, `/api/projects/${project.id}/tickets/${ticket.id}`);
    assert.equal(reopened.owner_mode, "open");
    assert.equal((await send(`/api/projects/${project.id}/tickets/${ticket.id}`, "PATCH", { status: "Done" }, { "If-Match": `"${reopened.version}"`, "X-Docket-Session": "pi/intruder" })).status, 200);
    const history = await request(server.origin, `/api/projects/${project.id}/tickets/${ticket.id}/history`);
    assert.ok(history.items.filter(item => item.kind === "ticket.owner_changed").length >= 2, "Ownership changes must be recorded");
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("epics: create from the ticket, assign, chip on the board, and filter", { timeout: 60000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-epic-ui-"));
  const session = `docket-epic-ui-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  try {
    const project = await request(server.origin, "/api/projects", "POST", { name: "Epics", key: "EPIC" });
    const classic = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Implement the retry policy" });
    const loose = await request(server.origin, `/api/projects/${project.id}/tickets`, "POST", { title: "Unrelated chore" });
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", `[data-ticket-id="${classic.id}"]`);
    await browser("wait", "--fn", "document.getElementById('ticket-epic') !== null");
    assert.match(await browser("eval", `[...document.getElementById('ticket-epic').options].map(o => o.textContent).join(',') === 'No epic' ? 'PASS' : 'FAIL'`), /PASS/);
    await browser("click", "#new-epic");
    await browser("fill", "#epic-input", "Checkout");
    await browser("click", "#epic-save");
    await browser("wait", "--fn", "document.getElementById('ticket-epic').value !== '' && document.getElementById('ticket-epic').selectedOptions[0].textContent === 'Checkout'");
    const created = await request(server.origin, `/api/projects/${project.id}/epics`);
    assert.deepEqual(created.items.map(epic => epic.name), ["Checkout"]);
    await browser("click", "#save-ticket");
    await browser("wait", "--fn", "!document.getElementById('save-ticket').disabled");
    await browser("click", "#close-ticket");
    await browser("wait", "--fn", "!document.getElementById('ticket-dialog').open");
    const saved = await request(server.origin, `/api/projects/${project.id}/tickets/${classic.id}`);
    assert.equal(saved.epic_id, created.items[0].id);
    assert.equal(saved.title, "Implement the retry policy", "The title stays clean: no area prefix");
    // The board chip names the epic, and the toolbar filter narrows to it.
    await browser("wait", "--fn", "document.querySelector('[data-ticket-id=\"" + classic.id + "\"] .epic-chip')?.textContent === 'Checkout'");
    assert.match(await browser("eval", `[...document.getElementById('epic-filter').options].map(o => o.textContent).join(',') === 'All epics,Checkout' ? 'PASS' : 'FAIL'`), /PASS/);
    await browser("eval", `(() => { const select = document.getElementById('epic-filter'); select.value = select.options[1].value; select.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`);
    await browser("wait", "--fn", `document.querySelectorAll('[data-ticket-id]').length === 1 && document.querySelector('[data-ticket-id]').getAttribute('data-ticket-id') === '${classic.id}'`);
    assert.equal((await request(server.origin, `/api/projects/${project.id}/tickets?epic=${created.items[0].id}`)).items.length, 1);
    assert.equal((await request(server.origin, `/api/projects/${project.id}/tickets`)).items.length, 2, "The filter must not delete or archive anything");
    if (process.env.DOCKET_SCREENSHOTS) {
      await mkdir(process.env.DOCKET_SCREENSHOTS, { recursive: true });
      await browser("eval", "document.getElementById('epic-filter').scrollIntoView({block:'center'}); true");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "epics-1440.png"));
      await browser("set", "viewport", "390", "844");
      await browser("screenshot", join(process.env.DOCKET_SCREENSHOTS, "epics-390.png"));
    }
    void loose;
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});

test("workflow drag: the last status reaches first place in one gesture", { timeout: 90000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), "docket-status-top-"));
  const session = `docket-status-top-${process.pid}`;
  const server = await startServer(join(directory, "test.sqlite"));
  const browser = async (...arguments_) => (await execute("agent-browser", ["--session", session, ...arguments_], { timeout: commandTimeoutMs, maxBuffer: outputBytesMax })).stdout;
  const evaluate = async expression => {
    const response = JSON.parse(await browser("eval", expression, "--json"));
    assert.equal(response.success, true);
    return response.data.result;
  };
  const point = async (selector, where = "center") => evaluate(`(() => {
    const bounds = document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect();
    const y = ${JSON.stringify(where)} === "center" ? bounds.top + bounds.height / 2 : bounds.top - 8;
    return {x: bounds.left + bounds.width / 2, y};
  })()`);
  const order = () => evaluate("[...document.querySelectorAll('.status-name')].map(input => input.value)");
  let pointer;
  try {
    const statuses = ["Queue", "Build", "Review", "Ship", "Done"];
    const project = await request(server.origin, "/api/projects", "POST", { name: "Top drop", key: "TOP", statuses });
    await browser("set", "viewport", "1440", "1000");
    await browser("open", `${server.origin}/projects/${project.id}`);
    await browser("click", "#project-settings");
    await browser("click", "#settings-nav-statuses");
    pointer = await connectNativeDrag(server.origin, browser);
    const begin = async source => {
      await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", ...source });
      await pointer.send("Input.dispatchMouseEvent", { type: "mousePressed", button: "left", buttons: 1, clickCount: 1, ...source });
      await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", buttons: 1, x: source.x, y: source.y - 12 });
      await browser("wait", ".status-dragging");
    };
    const release = async target => {
      await pointer.send("Input.dispatchMouseEvent", { type: "mouseMoved", buttons: 1, ...target });
      await delay(60);
      await pointer.send("Input.dispatchMouseEvent", { type: "mouseReleased", button: "left", buttons: 0, clickCount: 1, ...target });
      await browser("wait", "--fn", "!document.querySelector('.status-dragging')");
    };
    assert.deepEqual(await order(), statuses);
    // Dragging must not select the row text or an input's contents on the way.
    await begin(await point(".status-row:last-child .status-name"));
    assert.equal(await evaluate("window.getSelection().toString().length"), 0, "A drag must not start a document text selection");
    assert.equal(await evaluate("[...document.querySelectorAll('.status-name')].every(input => input.selectionStart === input.selectionEnd)"), true, "A drag must not highlight status names");
    await release(await point(".status-row:first-child"));
    assert.equal(await evaluate("[...document.querySelectorAll('.status-name')].every(input => input.selectionStart === input.selectionEnd)"), true, "A drag must not leave status names selected");
    assert.deepEqual(await order(), ["Done", "Queue", "Build", "Review", "Ship"], "One gesture must move the last status to first place");
    // And dropping above the list entirely is unambiguous.
    await begin(await point(".status-row:last-child .status-name"));
    await release(await point(".status-row:first-child", "above"));
    assert.deepEqual(await order(), ["Ship", "Done", "Queue", "Build", "Review"], "Releasing above the list must target the top");
    await browser("click", "#save-project");
    await browser("wait", "--fn", "!document.getElementById('project-dialog').open");
    assert.deepEqual((await request(server.origin, `/api/projects/${project.id}`)).statuses, ["Ship", "Done", "Queue", "Build", "Review"]);
  } finally {
    try { await browser("close"); } finally { await stopServer(server); await rm(directory, { recursive: true, force: true }); }
  }
});
