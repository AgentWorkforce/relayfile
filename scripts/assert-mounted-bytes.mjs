import { spawnSync } from 'node:child_process';
import { setTimeout as sleep } from 'node:timers/promises';

const [file, expected, deadlineArg, mode] = process.argv.slice(2);
const deadline = BigInt(deadlineArg);
const remainingMs = () => Number((deadline - process.hrtime.bigint()) / 1_000_000n);
const bytes = Buffer.from(expected);

for (let remaining = remainingMs(); remaining > 0; remaining = remainingMs()) {
  const read = spawnSync('cat', [file], { timeout: remaining, killSignal: 'SIGKILL' });
  if (read.error || read.status !== 0) {
    console.error('Mounted read failed:', read.error?.message ?? read.signal ?? read.status);
    process.exit(1);
  }
  if (process.hrtime.bigint() >= deadline) break;
  if (read.stdout.equals(bytes)) process.exit(0);
  if (mode !== 'retry') break;
  await sleep(Math.min(100, Math.max(0, Math.floor(remainingMs() / 2))));
}
console.error('Mounted bytes did not match within the deadline:', file);
process.exitCode = 1;
