import fs from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { gunzipSync } from 'node:zlib';
import * as tar from 'tar';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';

import { createTarGz } from './tar-gz.js';

interface Entry {
  path: string;
  type: string;
  mode: number | undefined;
  mtime: number | undefined;
  content: string;
}

let rootDir: string;

beforeEach(() => {
  rootDir = fs.mkdtempSync(path.join(tmpdir(), 'relay-tar-gz-'));
});

afterEach(() => {
  fs.rmSync(rootDir, { recursive: true, force: true });
});

function write(relativePath: string, content: string | Buffer, mode = 0o644): string {
  const absolutePath = path.join(rootDir, relativePath);
  fs.mkdirSync(path.dirname(absolutePath), { recursive: true });
  fs.writeFileSync(absolutePath, content);
  fs.chmodSync(absolutePath, mode);
  return relativePath;
}

/**
 * Decode with node-tar in strict mode, where every warning is an error. The
 * hosted import endpoint also parses uploads with strict node-tar.
 */
async function readEntries(archive: Buffer): Promise<Entry[]> {
  const entries: Entry[] = [];
  for await (const entry of tar.entries(gunzipSync(archive), { strict: true })) {
    entries.push({
      path: entry.path,
      type: entry.type,
      mode: entry.mode,
      // node-tar's extended headers carry sub-second mtimes; ours are whole seconds.
      mtime: Math.floor((entry.mtime?.getTime() ?? 0) / 1000),
      content: Buffer.from(await entry.bytes()).toString('base64'),
    });
  }
  return entries;
}

async function referenceArchive(files: string[]): Promise<Buffer> {
  const stream = tar.create({ gzip: true, cwd: rootDir, portable: true, follow: true }, files);
  return Buffer.from(await new Response(stream).arrayBuffer());
}

describe('createTarGz', () => {
  it('decodes to the same entries as a node-tar archive', async () => {
    const files = [
      write('empty.txt', ''),
      write('one-block.bin', Buffer.alloc(512, 0xff)),
      write('over-one-block.bin', Buffer.alloc(513, 0x01)),
      write('large.bin', Buffer.alloc(300_000, 0x7f)),
      write('bin/run.sh', '#!/bin/sh\n', 0o777),
      write('read-only.txt', 'locked\n', 0o444),
      write('with space/file.txt', 'space\n'),
      write('unicode/\u00e9\u4e2d\u{1f600}.txt', 'unicode\n'),
    ];
    // Straddle the 100-byte name field and the PAX length-digit boundaries.
    for (const length of [84, 85, 90, 91, 99, 100, 101, 155, 200]) {
      files.push(write(`n/${'x'.repeat(length - 2)}`, `${length}\n`));
    }
    files.push(write(`${'deep/'.repeat(60)}file.txt`, 'deep\n'));

    const entries = await readEntries(await createTarGz(rootDir, files));

    expect(entries.map((entry) => entry.path)).toEqual(files);
    expect(entries).toEqual(await readEntries(await referenceArchive(files)));
  });

  it('stores symlinks as the content they point at', async () => {
    write('target.txt', 'target\n');
    fs.symlinkSync('target.txt', path.join(rootDir, 'link.txt'));

    const [entry] = await readEntries(await createTarGz(rootDir, ['link.txt']));

    expect(entry).toMatchObject({ path: 'link.txt', type: 'File' });
    expect(Buffer.from(entry?.content ?? '', 'base64').toString()).toBe('target\n');
  });

  it('recurses into listed directories', async () => {
    write('submodule/a.txt', 'a\n');
    write('submodule/nested/b.txt', 'b\n');

    for (const listed of ['submodule', 'submodule/']) {
      const entries = await readEntries(await createTarGz(rootDir, [listed]));
      expect(entries.map((entry) => entry.path).sort()).toEqual([
        'submodule/',
        'submodule/a.txt',
        'submodule/nested/',
        'submodule/nested/b.txt',
      ]);
    }
  });

  it('stores every hard link and @-prefixed file as a regular file', async () => {
    // The import endpoint drops link entries, and node-tar reads a leading @
    // as "include this archive", so neither may leak into the output.
    write('a.txt', 'shared\n');
    fs.linkSync(path.join(rootDir, 'a.txt'), path.join(rootDir, 'b.txt'));
    write('@scope/c.txt', 'scoped\n');

    const entries = await readEntries(await createTarGz(rootDir, ['a.txt', 'b.txt', '@scope/c.txt']));

    expect(entries.map((entry) => [entry.path, entry.type])).toEqual([
      ['a.txt', 'File'],
      ['b.txt', 'File'],
      ['@scope/c.txt', 'File'],
    ]);
    expect(entries[1]?.content).toBe(entries[0]?.content);
  });

  it('rejects when a listed file is missing', async () => {
    write('kept.txt', 'kept\n');
    await expect(createTarGz(rootDir, ['kept.txt', 'deleted.txt'])).rejects.toMatchObject({ code: 'ENOENT' });
  });

  it('rejects when a listed symlink points at nothing', async () => {
    write('kept.txt', 'kept\n');
    fs.symlinkSync('missing-target.txt', path.join(rootDir, 'dangling.txt'));
    await expect(createTarGz(rootDir, ['kept.txt', 'dangling.txt'])).rejects.toMatchObject({ code: 'ENOENT' });
  });
});
