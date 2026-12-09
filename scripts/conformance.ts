#!/usr/bin/env npx tsx
/**
 * Relayfile API Conformance Suite
 *
 * Tests that any relayfile-compatible server correctly implements the
 * OpenAPI contract. Both the Go server and the Cloudflare Workers server
 * must pass this suite.
 *
 * Usage:
 *   # Against local Go server (starts it automatically):
 *   npx tsx scripts/conformance.ts
 *
 *   # Against an already-running server:
 *   RELAYFILE_BASE_URL=https://your-cloud.workers.dev npx tsx scripts/conformance.ts --remote
 *   # Set RELAYFILE_CONFORMANCE_WORKSPACE for a known tenant or
 *   # RELAYFILE_CONFORMANCE_SEED for a deterministic generated tenant.
 *
 *   # CI mode:
 *   npx tsx scripts/conformance.ts --ci
 */

import { execFileSync, spawn, ChildProcess } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync, unlinkSync, writeFileSync } from 'node:fs';
import { basename, dirname, join, resolve } from 'node:path';
import { tmpdir } from 'node:os';
import { createLocalRs256Auth, type LocalRs256Auth } from './test-utils/rsa-signer';

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------
const argv = process.argv.slice(2);
const flags = new Set(argv.filter((a) => a.startsWith('--')));
const CI = flags.has('--ci') || !!process.env.CI;
const REMOTE = flags.has('--remote');
const HELP = flags.has('--help') || argv.includes('-h');

const PORT = Number(process.env.RELAYFILE_PORT || 19090);
if (!Number.isInteger(PORT) || PORT < 1 || PORT > 65_535) {
  throw new Error(`RELAYFILE_PORT must be an integer from 1 to 65535, got ${process.env.RELAYFILE_PORT}`);
}
const BASE_URL = process.env.RELAYFILE_BASE_URL || `http://127.0.0.1:${PORT}`;
const REQUESTED_LOCAL_SERVER_BINARY = process.env.RELAYFILE_CONFORMANCE_BINARY
  ? resolve(process.env.RELAYFILE_CONFORMANCE_BINARY)
  : undefined;
const WORKSPACE = resolveWorkspace();
const DISABLE_SHARED_SECRET_JWT_ENV = `RELAYFILE_VERIFIER_ACCEPT_HS${256}`;

function resolveWorkspace(): string {
  const explicit = process.env.RELAYFILE_CONFORMANCE_WORKSPACE?.trim();
  if (explicit) return explicit;
  const seed = process.env.RELAYFILE_CONFORMANCE_SEED?.trim();
  if (seed) {
    if (!/^[A-Za-z0-9._-]{1,80}$/u.test(seed) || seed === "." || seed === "..") {
      throw new Error("RELAYFILE_CONFORMANCE_SEED must match [A-Za-z0-9._-]{1,80} and cannot be . or ..");
    }
    return `conformance-${seed}`;
  }
  if (REMOTE) return `conformance-${Date.now()}`;
  return 'conformance-legacy-v1';
}

// ---------------------------------------------------------------------------
// Terminal output
// ---------------------------------------------------------------------------
const R = '\x1b[0m';
const B = '\x1b[1m';
const DIM = '\x1b[2m';
const RED = '\x1b[31m';
const GREEN = '\x1b[32m';
const YELLOW = '\x1b[33m';
const CYAN = '\x1b[36m';

function ts() { return `${DIM}${new Date().toISOString().slice(11, 23)}${R}`; }
function log(icon: string, msg: string) { console.log(`${ts()} ${icon} ${msg}`); }
function step(label: string) { console.log(`\n${ts()} ${YELLOW}${B}▸ ${label}${R}`); }
function ok(msg: string) { log('✅', `${GREEN}${msg}${R}`); }
function fail(msg: string) { log('❌', `${RED}${msg}${R}`); }
function sleep(ms: number) { return new Promise<void>((r) => setTimeout(r, ms)); }

let rs256Auth: LocalRs256Auth | null = null;

function generateToken(
  agentName: string,
  scopes: string[],
  workspaceId: string = WORKSPACE,
): string {
  if (!rs256Auth) throw new Error('RS256 auth has not been initialized');
  return rs256Auth.generateToken(workspaceId, agentName, scopes, 3600);
}

const ALL_SCOPES = [
  'fs:read',
  'fs:write',
  'sync:read',
  'sync:trigger',
  'ops:read',
  'ops:replay',
  'admin:read',
  'admin:replay',
  'webhooks:read',
  'webhooks:write',
  'webhooks:replay',
];
let TOKEN_ALPHA = '';
let TOKEN_BETA = '';
let TOKEN_LIMITED = '';

// ---------------------------------------------------------------------------
// Response types for API validation
// ---------------------------------------------------------------------------
interface FileResponse {
  content: string;
  revision: string;
  semantics?: {
    properties?: Record<string, string>;
    relations?: string[];
    comments?: string[];
    permissions?: string[];
  };
}

interface QueryItem {
  path: string;
  properties?: Record<string, string>;
  relations?: string[];
}

interface TreeEntry {
  path: string;
  type: string;
}

interface EventEntry {
  type: string;
  path?: string;
}

interface WritebackItem {
  id: string;
  path: string;
  status?: string;
}

// ---------------------------------------------------------------------------
// HTTP helpers
// ---------------------------------------------------------------------------
let correlationCounter = 0;
function nextCorrId(): string { return `conf_${Date.now()}_${++correlationCounter}`; }

async function api(
  method: string,
  path: string,
  token: string = TOKEN_ALPHA,
  body?: unknown,
  headers?: Record<string, string>,
): Promise<{ status: number; data: any; headers: Headers }> {
  const url = `${BASE_URL}${path}`;
  const opts: RequestInit = {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      'X-Correlation-Id': nextCorrId(),
      'Content-Type': 'application/json',
      ...headers,
    },
  };
  if (body !== undefined) opts.body = JSON.stringify(body);
  const resp = await fetch(url, opts);
  const text = await resp.text();
  let data: any;
  try { data = JSON.parse(text); } catch { data = text; }
  return { status: resp.status, data, headers: resp.headers };
}

function ws(workspaceId: string = WORKSPACE): string {
  return `/v1/workspaces/${encodeURIComponent(workspaceId)}`;
}

function assert(condition: boolean, msg: string): void {
  if (!condition) throw new Error(`Assertion failed: ${msg}`);
}

function subscriptionId(data: any): string | undefined {
  const raw = data?.subscriptionId ?? data?.id;
  return typeof raw === 'string' && raw.length > 0 ? raw : undefined;
}

function subscriptionItems(data: any): any[] {
  if (Array.isArray(data)) return data;
  if (Array.isArray(data?.items)) return data.items;
  if (Array.isArray(data?.subscriptions)) return data.subscriptions;
  if (Array.isArray(data?.webhooks)) return data.webhooks;
  return [];
}

function errorCode(data: any): string | undefined {
  const raw = data?.code ?? data?.error;
  return typeof raw === 'string' ? raw : undefined;
}


function skipCloudOnlyWebhookRoute(testName: string, response: { status: number }): boolean {
  if (response.status !== 404) return false;
  throw new SkippedTest(`${testName}: webhook subscription routes are not implemented by this server`);
}

class SkippedTest extends Error {}

// ---------------------------------------------------------------------------
// Process management
// ---------------------------------------------------------------------------
let serverProcess: ChildProcess | null = null;
let localServerBinary: string | null = null;
let localServerBinaryOwned = false;
let localServerFixture: string | null = null;

function prepareLocalServerBinary(): string {
  if (REQUESTED_LOCAL_SERVER_BINARY) {
    if (existsSync(REQUESTED_LOCAL_SERVER_BINARY)) {
      throw new Error(`refusing to overwrite existing conformance binary: ${REQUESTED_LOCAL_SERVER_BINARY}`);
    }
    localServerBinaryOwned = true;
    localServerBinary = REQUESTED_LOCAL_SERVER_BINARY;
    return localServerBinary;
  }

  localServerFixture = mkdtempSync(join(tmpdir(), 'relayfile-conformance-'));
  writeFileSync(join(localServerFixture, '.relayfile-conformance-fixture'), '');
  localServerBinaryOwned = true;
  localServerBinary = join(localServerFixture, process.platform === 'win32' ? 'relayfile.exe' : 'relayfile');
  return localServerBinary;
}

function removeLocalServerFixture(): void {
  if (!localServerFixture) return;
  const marker = join(localServerFixture, '.relayfile-conformance-fixture');
  const expectedParent = resolve(tmpdir());
  if (
    !existsSync(marker) ||
    dirname(resolve(localServerFixture)) !== expectedParent ||
    !basename(localServerFixture).startsWith('relayfile-conformance-')
  ) {
    throw new Error(`refusing unsafe conformance fixture cleanup: ${localServerFixture}`);
  }
  rmSync(localServerFixture, { recursive: true });
  localServerFixture = null;
}

function waitForServerExit(child: ChildProcess, timeoutMs: number): Promise<boolean> {
  if (child.exitCode !== null || child.signalCode !== null) return Promise.resolve(true);
  return new Promise((resolveExit) => {
    let settled = false;
    const finish = (exited: boolean) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      child.off('exit', onExit);
      resolveExit(exited);
    };
    const onExit = () => finish(true);
    const timer = setTimeout(() => finish(false), timeoutMs);
    child.once('exit', onExit);
    if (child.exitCode !== null || child.signalCode !== null) finish(true);
  });
}

async function startServer(): Promise<void> {
  if (REMOTE) return;
  step('Building & starting local Go server');
  const binary = prepareLocalServerBinary();
  execFileSync('go', ['build', '-o', binary, './cmd/relayfile'], { stdio: 'inherit' });
  serverProcess = spawn(binary, [], {
    env: {
      ...process.env,
      RELAYFILE_ADDR: `:${PORT}`,
      RELAYFILE_BACKEND_PROFILE: 'memory',
      RELAYAUTH_JWKS_URL: rs256Auth?.jwksUrl ?? '',
      [DISABLE_SHARED_SECRET_JWT_ENV]: 'false',
      RELAYFILE_INTERNAL_HMAC_SECRET: 'conformance-local-internal-secret-not-production',
      RELAYFILE_EXTERNAL_WRITEBACK: 'true',
      E2E_TELEMETRY_DISABLED: '1',
    },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  serverProcess.stderr?.on('data', (d: Buffer) => {
    const line = d.toString().trim();
    if (line) log('📡', `${DIM}[server] ${line}${R}`);
  });
  // Wait for health
  let lastHealthError = '';
  const deadline = Date.now() + 10_000;
  while (Date.now() < deadline) {
    try {
      const r = await fetch(`${BASE_URL}/health`);
      if (r.ok) { ok('Server healthy'); return; }
    } catch (err) {
      lastHealthError = err instanceof Error ? err.message : String(err);
    }
    await sleep(200);
  }
  throw new Error(`Server health check timed out${lastHealthError ? `: last error: ${lastHealthError}` : ''}`);
}

async function stopServer() {
  const failures: string[] = [];
  if (serverProcess) {
    const child = serverProcess;
    serverProcess = null;
    if (child.exitCode === null && child.signalCode === null) {
      const termExit = waitForServerExit(child, 5_000);
      child.kill('SIGTERM');
      if (!(await termExit)) {
        const killExit = waitForServerExit(child, 2_000);
        child.kill('SIGKILL');
        if (!(await killExit)) failures.push(`conformance server process ${child.pid ?? 'unknown'} did not exit`);
      }
    }
  }
  if (rs256Auth) {
    try {
      await rs256Auth.close();
    } catch (error) {
      failures.push(`RS256 fixture close failed: ${error instanceof Error ? error.message : String(error)}`);
    }
    rs256Auth = null;
  }
  if (localServerBinaryOwned && localServerBinary && existsSync(localServerBinary)) {
    try {
      unlinkSync(localServerBinary);
    } catch (error) {
      failures.push(`local server binary cleanup failed: ${error instanceof Error ? error.message : String(error)}`);
    }
  }
  localServerBinary = null;
  localServerBinaryOwned = false;
  try {
    removeLocalServerFixture();
  } catch (error) {
    failures.push(`local server fixture cleanup failed: ${error instanceof Error ? error.message : String(error)}`);
  }
  if (failures.length > 0) throw new Error(failures.join('; '));
}

// ---------------------------------------------------------------------------
// Test runner
// ---------------------------------------------------------------------------
const passed: string[] = [];
const failed: string[] = [];
const skipped: string[] = [];

async function test(name: string, fn: () => Promise<void>) {
  try {
    await fn();
    ok(name);
    passed.push(name);
  } catch (err) {
    if (err instanceof SkippedTest) {
      log('⏭️ ', `${YELLOW}${err.message}${R}`);
      skipped.push(name);
      return;
    }
    const msg = err instanceof Error ? err.message : String(err);
    fail(`${name}: ${msg}`);
    failed.push(name);
  }
}

// ---------------------------------------------------------------------------
// Test suite
// ---------------------------------------------------------------------------
async function runSuite() {
  // ── 1. File CRUD ────────────────────────────────────────────────────

  step('File CRUD');

  await test('Create file with If-Match: 0', async () => {
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/readme.md`, TOKEN_ALPHA, {
      content: '# Hello from agent-alpha',
      semantics: {
        properties: { author: 'agent-alpha', intent: 'initial draft', status: 'wip' },
        relations: ['task-123'],
        comments: ['Created initial readme'],
      },
    }, { 'If-Match': '0' });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}: ${JSON.stringify(r.data)}`);
    assert(r.data.targetRevision !== undefined, 'Missing targetRevision in response');
  });

  await test('Create file with If-Match: * (wildcard)', async () => {
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/wildcard.md`, TOKEN_ALPHA, {
      content: 'Created with wildcard',
    }, { 'If-Match': '*' });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
  });

  await test('Read file returns content and metadata', async () => {
    const r = await api('GET', `${ws()}/fs/file?path=/docs/readme.md`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(r.data.content === '# Hello from agent-alpha', `Content mismatch: ${r.data.content}`);
    assert(r.data.revision !== undefined, 'Missing revision');
    assert(r.data.semantics?.properties?.author === 'agent-alpha', 'Missing semantics.properties.author');
    assert(r.data.semantics?.properties?.intent === 'initial draft', 'Missing semantics.properties.intent');
    assert(Array.isArray(r.data.semantics?.relations) && r.data.semantics.relations.includes('task-123'), 'Missing relation task-123');
    assert(Array.isArray(r.data.semantics?.comments) && r.data.semantics.comments.includes('Created initial readme'), 'Missing comment');
  });

  await test('Update file with correct revision', async () => {
    const read = await api('GET', `${ws()}/fs/file?path=/docs/readme.md`);
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/readme.md`, TOKEN_ALPHA, {
      content: '# Updated by alpha',
      semantics: {
        properties: { author: 'agent-alpha', intent: 'revision', status: 'review' },
        relations: ['task-123'],
        comments: ['Created initial readme'],
      },
    }, { 'If-Match': read.data.revision });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
  });

  await test('Update file with If-Match: * skips revision check', async () => {
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/wildcard.md`, TOKEN_ALPHA, {
      content: 'Updated with wildcard — no revision needed',
    }, { 'If-Match': '*' });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
  });

  await test('Delete file', async () => {
    // Create a file to delete
    await api('PUT', `${ws()}/fs/file?path=/docs/to-delete.md`, TOKEN_ALPHA, {
      content: 'delete me',
    }, { 'If-Match': '0' });
    const read = await api('GET', `${ws()}/fs/file?path=/docs/to-delete.md`);
    const r = await api('DELETE', `${ws()}/fs/file?path=/docs/to-delete.md`, TOKEN_ALPHA, undefined, {
      'If-Match': read.data.revision,
    });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
    const check = await api('GET', `${ws()}/fs/file?path=/docs/to-delete.md`);
    assert(check.status === 404, `Expected 404 after delete, got ${check.status}`);
  });

  await test('Delete file with If-Match: * works', async () => {
    await api('PUT', `${ws()}/fs/file?path=/docs/to-delete-wildcard.md`, TOKEN_ALPHA, {
      content: 'delete me too',
    }, { 'If-Match': '0' });
    const r = await api('DELETE', `${ws()}/fs/file?path=/docs/to-delete-wildcard.md`, TOKEN_ALPHA, undefined, {
      'If-Match': '*',
    });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
  });

  // ── 2. Conflict detection ──────────────────────────────────────────

  step('Optimistic Concurrency');

  await test('Stale revision returns 409 with conflict details', async () => {
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/readme.md`, TOKEN_ALPHA, {
      content: 'stale update',
    }, { 'If-Match': 'rev_nonexistent' });
    assert(r.status === 409, `Expected 409, got ${r.status}`);
    assert(r.data.currentRevision !== undefined, 'Missing currentRevision in conflict response');
    assert(r.data.expectedRevision === 'rev_nonexistent', 'Missing expectedRevision');
  });

  await test('If-Match: 0 fails for existing file', async () => {
    const r = await api('PUT', `${ws()}/fs/file?path=/docs/readme.md`, TOKEN_ALPHA, {
      content: 'should fail',
    }, { 'If-Match': '0' });
    assert(r.status === 409, `Expected 409 for duplicate creation, got ${r.status}`);
  });

  // ── 3. Cross-agent visibility ──────────────────────────────────────

  step('Cross-Agent Visibility');

  await test('Agent beta reads alpha\'s file with full metadata', async () => {
    const r = await api('GET', `${ws()}/fs/file?path=/docs/readme.md`, TOKEN_BETA);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(r.data.content.includes('Updated by alpha'), `Beta can't see alpha's content: ${r.data.content}`);
    assert(r.data.semantics?.properties?.author === 'agent-alpha', 'Beta can\'t see alpha\'s author metadata');
    assert(r.data.semantics?.properties?.intent === 'revision', 'Beta can\'t see alpha\'s intent metadata');
  });

  await test('Agent beta creates file, alpha can read it', async () => {
    await api('PUT', `${ws()}/fs/file?path=/docs/design.md`, TOKEN_BETA, {
      content: '# Design by beta',
      semantics: {
        properties: { author: 'agent-beta', intent: 'architecture review', priority: 'high' },
        relations: ['task-456', 'task-123'],
        comments: ['Linked to same task as readme'],
      },
    }, { 'If-Match': '0' });
    const r = await api('GET', `${ws()}/fs/file?path=/docs/design.md`, TOKEN_ALPHA);
    assert(r.status === 200, `Alpha can't read beta's file: ${r.status}`);
    assert(r.data.semantics?.properties?.author === 'agent-beta', 'Alpha can\'t see beta\'s author');
    assert(r.data.semantics?.properties?.intent === 'architecture review', 'Alpha can\'t see beta\'s intent');
  });

  // ── 4. Metadata queries ────────────────────────────────────────────

  step('Metadata Queries');

  await test('Query by property (author=agent-beta)', async () => {
    const r = await api('GET', `${ws()}/fs/query?property.author=agent-beta`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(Array.isArray(r.data.items), 'Missing items array');
    assert(r.data.items.length >= 1, `Expected at least 1 result, got ${r.data.items.length}`);
    assert(r.data.items.every((i: QueryItem) => i.properties?.author === 'agent-beta'), 'Non-beta file in results');
  });

  await test('Query by relation (task-123) finds files from both agents', async () => {
    const r = await api('GET', `${ws()}/fs/query?relation=task-123`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(r.data.items.length >= 2, `Expected at least 2 results (both agents), got ${r.data.items.length}`);
    const paths = r.data.items.map((i: QueryItem) => i.path);
    assert(paths.includes('/docs/readme.md'), 'Missing readme.md in relation query');
    assert(paths.includes('/docs/design.md'), 'Missing design.md in relation query');
  });

  await test('Query by comment', async () => {
    const r = await api('GET', `${ws()}/fs/query?comment=${encodeURIComponent('Created initial readme')}`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(r.data.items.length >= 1, `Expected at least 1 result for comment query, got ${r.data.items.length}`);
  });

  // ── 5. Tree listing ────────────────────────────────────────────────

  step('Tree Listing');

  await test('Tree lists files and directories', async () => {
    const r = await api('GET', `${ws()}/fs/tree?path=/&depth=3`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(Array.isArray(r.data.entries), 'Missing entries array');
    const paths = r.data.entries.map((e: TreeEntry) => e.path);
    assert(paths.includes('/docs/readme.md'), 'Missing readme.md in tree');
    assert(paths.includes('/docs/design.md'), 'Missing design.md in tree');
  });

  // ── 6. Bulk operations ─────────────────────────────────────────────

  step('Bulk Operations');

  await test('Bulk write creates multiple files', async () => {
    const r = await api('POST', `${ws()}/fs/bulk`, TOKEN_ALPHA, {
      files: [
        { path: '/src/main.go', content: 'package main', semantics: { properties: { author: 'agent-alpha' } } },
        { path: '/src/utils.go', content: 'package utils' },
        { path: '/tests/main_test.go', content: 'package main_test' },
      ],
    });
    assert(r.status === 200 || r.status === 202, `Expected 200/202, got ${r.status}`);
    assert(r.data.written === 3, `Expected 3 written, got ${r.data.written}`);
    assert(!r.data.errors || r.data.errors.length === 0, `Unexpected errors: ${JSON.stringify(r.data.errors)}`);
  });

  // ── 7. Events feed ─────────────────────────────────────────────────

  step('Events Feed');

  await test('Events feed contains all mutations', async () => {
    const r = await api('GET', `${ws()}/fs/events?limit=50`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    assert(Array.isArray(r.data.events), 'Missing events array');
    assert(r.data.events.length >= 5, `Expected at least 5 events, got ${r.data.events.length}`);
    const types = new Set(r.data.events.map((e: EventEntry) => e.type));
    assert(types.has('file.created'), 'Missing file.created events');
  });

  // ── 8. Outbound webhooks ───────────────────────────────────────────

  await webhooksSection();

  // ── 9. Export ───────────────────────────────────────────────────────

  step('Export');

  await test('JSON export returns all files with metadata', async () => {
    const r = await api('GET', `${ws()}/fs/export?format=json`);
    assert(r.status === 200, `Expected 200, got ${r.status}`);
    const files = Array.isArray(r.data) ? r.data : r.data.files;
    assert(Array.isArray(files) && files.length >= 4, `Expected at least 4 files in export, got ${files?.length}`);
    const readme = files.find((f: FileResponse & { path: string }) => f.path === '/docs/readme.md');
    assert(readme !== undefined, 'readme.md missing from export');
    assert(readme.semantics?.properties?.author === 'agent-alpha', 'Export missing semantics');
  });

  // ── 10. Writeback lifecycle ────────────────────────────────────────

  step('Writeback Lifecycle');

  await test('Pending writebacks list and ack cycle', async () => {
    // Create a fresh file to generate a writeback item
    await api('PUT', `${ws()}/fs/file?path=/writeback/test.md`, TOKEN_ALPHA, {
      content: 'writeback test',
    }, { 'If-Match': '0' });

    const pending = await api('GET', `${ws()}/writeback/pending`);
    assert(pending.status === 200, `Expected 200 for pending, got ${pending.status}`);
    assert(Array.isArray(pending.data), 'Pending response should be an array');

    assert(pending.data.length > 0, 'Expected at least one pending writeback after file creation');
    const item = pending.data.find((i: WritebackItem) => i.path === '/writeback/test.md');
    assert(item !== undefined, 'Expected pending writeback for /writeback/test.md');

    // ACK it
    const ack = await api('POST', `${ws()}/writeback/${item.id}/ack`, TOKEN_ALPHA, {
      success: true,
    });
    assert(ack.status === 200, `Expected 200 for ack, got ${ack.status}`);

    // Verify op status
    const op = await api('GET', `${ws()}/ops/${item.id}`);
    assert(op.status === 200, `Expected 200 for op, got ${op.status}`);
    assert(op.data.status === 'succeeded', `Expected op status succeeded, got ${op.data.status}`);

    // Verify item is filtered from pending
    const pendingAfter = await api('GET', `${ws()}/writeback/pending`);
    const stillPending = pendingAfter.data.find((i: WritebackItem) => i.id === item.id);
    assert(!stillPending, `Acked item ${item.id} still appears in pending writebacks`);
    ok('  Acked item correctly filtered from pending');
  });

  // ── 11. ACL / Permission enforcement ───────────────────────────────

  step('ACL Permission Enforcement');

  await test('ACL marker denies access to unauthorized agent', async () => {
    // Create a token with the finance scope for setup
    const TOKEN_FINANCE = generateToken('agent-finance', ['fs:read', 'fs:write', 'finance']);

    // Create a finance directory with ACL marker
    const aclWrite = await api('PUT', `${ws()}/fs/file?path=/finance/.relayfile.acl`, TOKEN_FINANCE, {
      content: '',
      semantics: { permissions: ['scope:finance'] },
    }, { 'If-Match': '0' });
    assert(aclWrite.status === 200 || aclWrite.status === 202,
      `ACL marker creation failed: ${aclWrite.status} ${JSON.stringify(aclWrite.data)}`);

    // Create a file under the finance directory (using finance-scoped token)
    const fileWrite = await api('PUT', `${ws()}/fs/file?path=/finance/report.md`, TOKEN_FINANCE, {
      content: 'Sensitive financial data',
      semantics: { properties: { type: 'financial-report' } },
    }, { 'If-Match': '0' });
    assert(fileWrite.status === 200 || fileWrite.status === 202,
      `Finance file creation failed: ${fileWrite.status} ${JSON.stringify(fileWrite.data)}`);

    // Finance-scoped agent CAN read the file
    const allowed = await api('GET', `${ws()}/fs/file?path=/finance/report.md`, TOKEN_FINANCE);
    assert(allowed.status === 200, `Finance agent should be able to read: ${allowed.status}`);

    // A token WITHOUT the finance scope should be denied
    const TOKEN_NO_FINANCE = generateToken('agent-no-finance', ['fs:read', 'fs:write']);
    const r = await api('GET', `${ws()}/fs/file?path=/finance/report.md`, TOKEN_NO_FINANCE);
    // Should be 403 if ACL enforcement is implemented.
    // Known gap: some implementations return 200 instead of 403, indicating
    // ACL enforcement is not active. This is tracked as a conformance gap
    // and should be resolved — accepting 200 here prevents regressions from
    // being caught once ACL enforcement is implemented.
    if (r.status === 403) {
      ok('  ACL correctly denied access (403)');
    } else if (r.status === 200) {
      log('⚠️ ', `${YELLOW}ACL enforcement gap — got 200 instead of 403. This MUST be fixed before ACL is considered conformant.${R}`);
      failed.push('ACL enforcement gap (200 instead of 403)');
    } else {
      assert(false, `Unexpected status ${r.status}: ${JSON.stringify(r.data)}`);
    }
  });

  // ── 12. WebSocket catch-up ─────────────────────────────────────────

  step('WebSocket');

  await test('WebSocket upgrade and catch-up events', async () => {
    if (typeof globalThis.WebSocket === 'undefined') {
      throw new SkippedTest('WebSocket upgrade and catch-up events: Node < 22 has no global WebSocket');
    }

    // NOTE: Passing JWT in query string is a known security concern (tokens may appear
    // in server logs, proxy logs, and Referer headers). Production deployments should
    // use a WebSocket sub-protocol or initial-message auth instead. This approach is
    // acceptable only for local conformance testing.
    const wsUrl = `${BASE_URL.replace('http', 'ws')}${ws()}/fs/ws?token=${TOKEN_ALPHA}`;
    const ws_conn = new WebSocket(wsUrl);
    const events: any[] = [];

    await new Promise<void>((resolve, reject) => {
      const timeout = setTimeout(() => {
        ws_conn.close();
        if (events.length > 0) resolve();
        else reject(new Error('WebSocket timeout — no catch-up events received'));
      }, 5_000);

      ws_conn.addEventListener('message', (event) => {
        const data = JSON.parse(typeof event.data === 'string' ? event.data : '{}');
        if (data.type && data.type !== 'pong') {
          events.push(data);
        }
        // After receiving several catch-up events, we're good
        if (events.length >= 5) {
          clearTimeout(timeout);
          ws_conn.close();
          resolve();
        }
      });

      ws_conn.addEventListener('error', () => {
        clearTimeout(timeout);
        reject(new Error('WebSocket connection error'));
      });
    });

    assert(events.length >= 1, `Expected catch-up events, got ${events.length}`);
    log('🔌', `WebSocket delivered ${events.length} catch-up events`);
  });

  // ── 13. Concurrent writes from multiple agents ─────────────────────

  step('Concurrent Multi-Agent Writes');

  await test('Parallel writes from two agents to different files', async () => {
    const writes = [];
    for (let i = 0; i < 5; i++) {
      writes.push(
        api('PUT', `${ws()}/fs/file?path=/concurrent/alpha-${i}.md`, TOKEN_ALPHA, {
          content: `alpha ${i}`,
          semantics: { properties: { author: 'agent-alpha', batch: String(i) } },
        }, { 'If-Match': '0' }),
      );
      writes.push(
        api('PUT', `${ws()}/fs/file?path=/concurrent/beta-${i}.md`, TOKEN_BETA, {
          content: `beta ${i}`,
          semantics: { properties: { author: 'agent-beta', batch: String(i) } },
        }, { 'If-Match': '0' }),
      );
    }
    const results = await Promise.all(writes);
    const succeeded = results.filter((r) => r.status === 200 || r.status === 202);
    assert(succeeded.length === 10, `Expected 10 successful writes, got ${succeeded.length}`);

    // Verify all files exist
    const tree = await api('GET', `${ws()}/fs/tree?path=/concurrent&depth=1`);
    assert(tree.status === 200, `Tree listing failed: ${tree.status}`);
    assert(tree.data.entries.length >= 10, `Expected 10 files, got ${tree.data.entries.length}`);
  });

  await test('Same-file concurrent write produces exactly one conflict', async () => {
    // Create a file both agents will race on
    await api('PUT', `${ws()}/fs/file?path=/race/target.md`, TOKEN_ALPHA, {
      content: 'original',
    }, { 'If-Match': '0' });
    const read = await api('GET', `${ws()}/fs/file?path=/race/target.md`);
    const rev = read.data.revision;

    // Both try to update with the same base revision
    const [a, b] = await Promise.all([
      api('PUT', `${ws()}/fs/file?path=/race/target.md`, TOKEN_ALPHA, {
        content: 'alpha wins',
      }, { 'If-Match': rev }),
      api('PUT', `${ws()}/fs/file?path=/race/target.md`, TOKEN_BETA, {
        content: 'beta wins',
      }, { 'If-Match': rev }),
    ]);

    const statuses = [a.status, b.status].sort();
    // One should succeed (200/202), the other should conflict (409)
    const successCount = statuses.filter((s) => s === 200 || s === 202).length;
    const conflictCount = statuses.filter((s) => s === 409).length;
    assert(successCount === 1 && conflictCount === 1,
      `Expected 1 success + 1 conflict, got statuses: ${statuses.join(', ')}`);
  });
}

async function webhooksSection() {
  step('Outbound Webhooks');

  await test('register + list + delete subscription lifecycle', async () => {
    const create = await api('POST', `${ws()}/webhooks`, TOKEN_ALPHA, {
      url: `https://example.com/relayfile/conformance/${Date.now()}`,
      pathGlobs: ['/webhooks/lifecycle/**'],
      secret: 'conformance-webhook-secret',
    });
    if (skipCloudOnlyWebhookRoute('register + list + delete subscription lifecycle', create)) return;
    assert(create.status === 201, `Expected 201, got ${create.status}: ${JSON.stringify(create.data)}`);
    const id = subscriptionId(create.data);
    assert(id !== undefined, `Missing subscriptionId in response: ${JSON.stringify(create.data)}`);

    const listed = await api('GET', `${ws()}/webhooks`, TOKEN_ALPHA);
    assert(listed.status === 200, `Expected 200, got ${listed.status}: ${JSON.stringify(listed.data)}`);
    const items = subscriptionItems(listed.data);
    assert(items.some((item) => subscriptionId(item) === id), `Created subscription ${id} missing from list`);

    const deleted = await api('DELETE', `${ws()}/webhooks/${encodeURIComponent(id)}`, TOKEN_ALPHA);
    assert(deleted.status === 204, `Expected 204, got ${deleted.status}: ${JSON.stringify(deleted.data)}`);

    const listedAfter = await api('GET', `${ws()}/webhooks`, TOKEN_ALPHA);
    assert(listedAfter.status === 200, `Expected 200 after delete, got ${listedAfter.status}`);
    const afterItems = subscriptionItems(listedAfter.data);
    assert(!afterItems.some((item) => subscriptionId(item) === id), `Deleted subscription ${id} still listed`);
  });

  await test('SSRF rejection', async () => {
    const loopback = await api('POST', `${ws()}/webhooks`, TOKEN_ALPHA, {
      url: 'https://127.0.0.1/hook',
      pathGlobs: ['/webhooks/ssrf/**'],
      secret: 'conformance-webhook-secret',
    });
    if (skipCloudOnlyWebhookRoute('SSRF rejection', loopback)) return;
    assert(loopback.status === 400, `Expected 400 for loopback URL, got ${loopback.status}: ${JSON.stringify(loopback.data)}`);
    assert(errorCode(loopback.data) === 'invalid_webhook_url',
      `Expected invalid_webhook_url for loopback URL, got ${JSON.stringify(loopback.data)}`);

    const plaintext = await api('POST', `${ws()}/webhooks`, TOKEN_ALPHA, {
      url: 'http://example.com/hook',
      pathGlobs: ['/webhooks/ssrf/**'],
      secret: 'conformance-webhook-secret',
    });
    assert(plaintext.status === 400, `Expected 400 for non-https URL, got ${plaintext.status}: ${JSON.stringify(plaintext.data)}`);
    assert(errorCode(plaintext.data) === 'invalid_webhook_url',
      `Expected invalid_webhook_url for non-https URL, got ${JSON.stringify(plaintext.data)}`);
  });

  await test('Scope enforcement', async () => {
    const tokenPathScoped = generateToken('agent-webhook-path-scoped', [
      'relayfile:fs:write:/webhooks/scoped/**',
      'relayfile:webhooks:write:/webhooks/scoped/**',
    ]);
    const create = await api('POST', `${ws()}/webhooks`, tokenPathScoped, {
      url: `https://example.com/relayfile/scoped/${Date.now()}`,
      pathGlobs: ['/webhooks/scoped/**'],
      secret: 'conformance-webhook-secret',
    });
    if (skipCloudOnlyWebhookRoute('Scope enforcement', create)) return;
    assert(create.status === 201, `Expected 201 for matching path-scoped token, got ${create.status}: ${JSON.stringify(create.data)}`);
    const id = subscriptionId(create.data);
    assert(id !== undefined, `Missing subscriptionId in scoped create response: ${JSON.stringify(create.data)}`);

    const listed = await api('GET', `${ws()}/webhooks`, tokenPathScoped);
    assert(listed.status === 403, `Expected 403 for path-scoped list, got ${listed.status}: ${JSON.stringify(listed.data)}`);

    const deleted = await api('DELETE', `${ws()}/webhooks/${encodeURIComponent(id)}`, tokenPathScoped);
    assert(deleted.status === 403, `Expected 403 for path-scoped delete, got ${deleted.status}: ${JSON.stringify(deleted.data)}`);

    const cleanup = await api('DELETE', `${ws()}/webhooks/${encodeURIComponent(id)}`, TOKEN_ALPHA);
    assert(cleanup.status === 204, `Expected 204 for cleanup delete, got ${cleanup.status}: ${JSON.stringify(cleanup.data)}`);
  });

  await test('DLQ endpoint', async () => {
    const r = await api('GET', `${ws()}/sync/dead-letter`, TOKEN_ALPHA);
    assert(r.status === 200, `Expected 200, got ${r.status}: ${JSON.stringify(r.data)}`);
    assert(Array.isArray(r.data?.items), `Expected items array, got ${JSON.stringify(r.data)}`);
  });
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------
async function main() {
  if (HELP) {
    console.log(`Relayfile API Conformance Suite

Usage:
  npx tsx scripts/conformance.ts [--ci] [--remote] [--help]

Environment:
  RELAYFILE_BASE_URL  Base URL when using --remote
  RELAYFILE_PORT      Local server port when not using --remote
  RELAYFILE_CONFORMANCE_BINARY  Optional non-existent local server binary path (never overwritten)
  RELAYFILE_CONFORMANCE_WORKSPACE  Explicit workspace (remote otherwise creates a fresh one)
  RELAYFILE_CONFORMANCE_SEED       Deterministic workspace suffix when no explicit workspace is set
`);
    return;
  }

  rs256Auth = await createLocalRs256Auth();
  TOKEN_ALPHA = generateToken('agent-alpha', ALL_SCOPES);
  TOKEN_BETA = generateToken('agent-beta', ALL_SCOPES);
  TOKEN_LIMITED = generateToken('agent-limited', ['fs:read']);

  console.log(`
${B}${CYAN}╔══════════════════════════════════════════════╗
║      Relayfile API Conformance Suite         ║
╚══════════════════════════════════════════════╝${R}
`);
  log('🌐', `Server: ${B}${BASE_URL}${R}`);
  log('🔑', `JWKS:   ${B}${rs256Auth.jwksUrl}${R}`);
  log('⚙️ ', `Mode:   ${B}${REMOTE ? 'Remote' : 'Local'} ${CI ? '(CI)' : ''}${R}`);
  log('🗂️ ', `Workspace: ${B}${WORKSPACE}${R}`);

  try {
    await startServer();
    await runSuite();
  } catch (error) {
    failed.push(String(error));
  } finally {
    await stopServer().catch((error) => failed.push(`cleanup: ${error}`));

    console.log(`
${B}${CYAN}╔══════════════════════════════════════════════╗
║                  Results                     ║
╚══════════════════════════════════════════════╝${R}
`);
    if (passed.length > 0) {
      log('✅', `${GREEN}${B}${passed.length} passed${R}`);
      for (const t of passed) log('  ', `${GREEN}• ${t}${R}`);
    }
    if (failed.length > 0) {
      console.log();
      log('❌', `${RED}${B}${failed.length} failed${R}`);
      for (const t of failed) log('  ', `${RED}• ${t}${R}`);
    }
    if (skipped.length > 0) {
      console.log();
      log('⏭️ ', `${YELLOW}${B}${skipped.length} skipped${R}`);
      for (const t of skipped) log('  ', `${YELLOW}• ${t}${R}`);
    }
    console.log();

    if (failed.length > 0) process.exit(1);
  }
}

main().catch(async (err) => {
  fail(err instanceof Error ? err.message : String(err));
  await stopServer().catch((error) => failed.push(`cleanup: ${error}`));
  process.exit(1);
});
