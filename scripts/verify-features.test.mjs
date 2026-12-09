import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

function runTier5({ live, requireLive = false }) {
  const env = { ...process.env };
  delete env.RELAYFILE_LIVE;
  if (live) env.RELAYFILE_LIVE = '1';
  const args = ['scripts/verify-features.mjs', '--tier', '5', '--json'];
  if (requireLive) args.push('--require-live');
  const result = spawnSync(process.execPath, args, { cwd: process.cwd(), env, encoding: 'utf8' });
  const lines = result.stdout.trim().split('\n');
  const report = JSON.parse(lines.at(-1));
  return { result, report };
}

test('tier 5 without live opt-in is SKIP and fails a required-live gate', () => {
  const optional = runTier5({ live: false });
  assert.equal(optional.result.status, 0);
  assert.deepEqual(optional.report.totals, { PASS: 0, FAIL: 0, SKIP: 1, MANUAL: 0 });

  const required = runTier5({ live: false, requireLive: true });
  assert.equal(required.result.status, 1);
  assert.deepEqual(required.report.totals, { PASS: 0, FAIL: 0, SKIP: 1, MANUAL: 0 });
});

test('tier 5 live opt-in stays MANUAL instead of passing the mocked SDK E2E', () => {
  const optional = runTier5({ live: true });
  assert.equal(optional.result.status, 0);
  assert.deepEqual(optional.report.totals, { PASS: 0, FAIL: 0, SKIP: 0, MANUAL: 1 });
  assert.match(optional.report.results[0].detail, /checked-in SDK E2E is mocked/);

  const required = runTier5({ live: true, requireLive: true });
  assert.equal(required.result.status, 1);
  assert.deepEqual(required.report.totals, { PASS: 0, FAIL: 0, SKIP: 0, MANUAL: 1 });
});

test('runbook results remain valid one-line JSON for arbitrary details', () => {
  const detail = 'windows\\path\n"quoted"\tcontrol';
  const result = spawnSync('bash', [
    '-c',
    'source scripts/feature-runbook-lib.sh; vf_result PASS sample-procedure "$1"',
    'vf-result-test',
    detail,
  ], { cwd: process.cwd(), encoding: 'utf8' });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim().split('\n').length, 1);
  assert.deepEqual(JSON.parse(result.stdout), {
    status: 'PASS',
    procedure: 'sample-procedure',
    detail,
  });
});

test('mounted byte assertions enforce read status, exact bytes and the shared deadline', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'mounted-bytes-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const file = join(root, 'fixture');
  const cat = join(root, 'cat');
  const run = (mode, budget = 2000) => {
    const deadline = process.hrtime.bigint() + BigInt(budget) * 1_000_000n;
    return spawnSync(process.execPath, [
      'scripts/assert-mounted-bytes.mjs', file, 'after!', String(deadline), mode,
    ], { env: { ...process.env, PATH: root + ':' + process.env.PATH }, timeout: budget + 2000 });
  };
  for (const mode of ['once', 'retry']) {
    writeFileSync(cat, '#!/bin/sh\nexec sleep 30\n', { mode: 0o755 });
    const stalled = run(mode, 500);
    assert.equal(stalled.status, 1);
    assert.match(stalled.stderr.toString(), /ETIMEDOUT/);
    writeFileSync(cat, "#!/bin/sh\nprintf 'after!'\nexit 1\n");
    assert.equal(run(mode).status, 1);
  }
  rmSync(cat);
  writeFileSync(file, 'after!\n');
  assert.equal(run('once').status, 1);
  assert.equal(run('retry', 500).status, 1);
  writeFileSync(file, 'after!');
  assert.equal(run('once').status, 0);
  writeFileSync(cat, `#!/bin/sh
if [ -f "$1.seen" ]; then exec /bin/cat "$1"; fi
touch "$1.seen"
printf before
`, { mode: 0o755 });
  assert.equal(run('retry').status, 0);
});

test('fixture home and cleanup stay inside the original temp parent', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'feature-home-test-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const result = spawnSync('bash', ['-eu', '-c', `
    source scripts/feature-runbook-lib.sh
    mkdir "$TMPDIR/fixtures" "$TMPDIR/other"
    TMPDIR="$TMPDIR/fixtures"
    vf_start offline
    owned=$VF_CASE_ROOT
    [[ "$HOME" == "$owned/home" && "$AGENT_RELAY_HOME" == "$owned/agent-relay" ]]
    VF_CASE_ROOT="$TMPDIR/../other/$(basename "$owned")"
    mkdir "$VF_CASE_ROOT"
    touch "$VF_CASE_ROOT/.relayfile-feature-fixture"
    if vf_cleanup; then exit 1; fi
    [[ -f "$VF_CASE_ROOT/.relayfile-feature-fixture" ]]
    VF_CASE_ROOT="$owned"
    vf_cleanup
    [[ ! -e "$owned" ]]
  `], { env: { ...process.env, TMPDIR: root }, encoding: 'utf8' });
  assert.equal(result.status, 0, result.stderr);
});

test('required live selector accepts equals syntax and rejects deterministic-only selection', () => {
  for (const [tier, status] of [['5', 1], ['deterministic', 2]]) {
    const result = spawnSync(process.execPath, ['scripts/verify-features.mjs', '--tier=' + tier, '--require-live'], {
      env: { ...process.env, RELAYFILE_LIVE: '' }, encoding: 'utf8',
    });
    assert.equal(result.status, status, result.stderr);
    if (tier === '5') assert.match(result.stdout, /SKIP tier=5/);
  }
});
