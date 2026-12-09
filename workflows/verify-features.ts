/**
 * Tier-aware Relayfile feature verification.
 *
 * Run: agent-relay run workflows/verify-features.ts
 * Optional: RELAYFILE_FEATURE_LIVE_TIER=3|5|6 RELAYFILE_REQUIRE_LIVE=1
 */
import { randomUUID } from 'node:crypto';
import { workflow } from '@agent-relay/sdk/workflows';

async function main() {
  const reports = `.workflow-artifacts/verify-features/${randomUUID()}`;
  const result = await workflow('relayfile-verify-features')
    .description('Validate the authoritative catalog, deterministic local/packed tiers, and an explicitly selected live tier with honest result accounting.')
    .pattern('pipeline')
    .channel('wf-relayfile-verify-features')
    .maxConcurrency(1)
    .timeout(3_600_000)
    .step('catalog-contract', {
      type: 'deterministic',
      command: 'npm run features:validate && npm run features:test',
      captureOutput: true,
      failOnError: true,
    })
    .step('deterministic-tiers', {
      type: 'deterministic',
      dependsOn: ['catalog-contract'],
      command: `npm run features:verify -- --tier deterministic --report ${reports}/deterministic.json`,
      captureOutput: true,
      failOnError: true,
    })
    .step('explicit-live-tier', {
      type: 'deterministic',
      dependsOn: ['deterministic-tiers'],
      command: [
        'if [ -z "${RELAYFILE_FEATURE_LIVE_TIER:-}" ]; then',
        '  if [ "${RELAYFILE_REQUIRE_LIVE:-0}" = 1 ]; then echo "Required live tier is missing" >&2; exit 1; fi',
        '  echo "SKIP live-tier: RELAYFILE_FEATURE_LIVE_TIER is absent"',
        'else',
        '  case "$RELAYFILE_FEATURE_LIVE_TIER" in 3|5|6) ;; *) echo "Invalid live tier" >&2; exit 2 ;; esac',
        '  REQUIRE=""',
        '  if [ "${RELAYFILE_REQUIRE_LIVE:-0}" = "1" ]; then REQUIRE="--require-live"; fi',
        `  npm run features:verify -- --tier "$RELAYFILE_FEATURE_LIVE_TIER" $REQUIRE --report ${reports}/live.json`,
        'fi',
      ].join('\n'),
      captureOutput: true,
      failOnError: true,
    })
    .step('verify-evidence', {
      type: 'deterministic',
      dependsOn: ['explicit-live-tier'],
      command: [
        `node -e "if(require('./${reports}/deterministic.json').totals.FAIL) process.exit(1)"`,
        `if [ -n "$RELAYFILE_FEATURE_LIVE_TIER" ]; then node -e "if(require('./${reports}/live.json').totals.FAIL) process.exit(1)"; fi`,
      ].join(' && '),
      captureOutput: true,
      failOnError: true,
    })
    .run({ cwd: process.cwd() });
  if (result.status !== 'completed') throw new Error(`Verification workflow ended with ${result.status}`);
  console.log(result.status);
}

main().catch((error) => {
  console.error(error);
  process.exit(1);
});
