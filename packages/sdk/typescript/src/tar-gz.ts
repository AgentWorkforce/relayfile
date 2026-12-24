import fs from 'node:fs';
import path from 'node:path';
import { Readable } from 'node:stream';
import { pipeline } from 'node:stream/promises';
import { createGzip } from 'node:zlib';

const BLOCK_SIZE = 512;
const NAME_SIZE = 100;
const MAX_OCTAL_SIZE = 0o77777777777;
const READ_CHUNK_SIZE = 64 * 1024;

/** The zero bytes that bring a record of `size` bytes up to a block boundary. */
function blockPadding(size: number): Buffer {
  const remainder = size % BLOCK_SIZE;
  return Buffer.alloc(remainder === 0 ? 0 : BLOCK_SIZE - remainder);
}

function encodeHeader(name: string, type: '0' | '5' | 'x', mode: number, size: number, mtime: number): Buffer {
  const header = Buffer.alloc(BLOCK_SIZE);
  const writeOctal = (value: number, offset: number, width: number): void => {
    header.write(value.toString(8).padStart(width - 1, '0'), offset, width - 1, 'latin1');
  };

  header.write(name, 0, NAME_SIZE, 'utf8');
  writeOctal(mode, 100, 8);
  writeOctal(size, 124, 12);
  writeOctal(mtime, 136, 12);
  header.write(type, 156, 'latin1');
  header.write('ustar\u000000', 257, 'latin1');

  // The checksum is computed with its own field filled with spaces.
  header.fill(' ', 148, 156);
  const checksum = header.reduce((sum, byte) => sum + byte, 0);
  header.write(`${checksum.toString(8).padStart(6, '0')}\0 `, 148, 'latin1');
  return header;
}

/** PAX records are `<length> <key>=<value>\n`, where length counts itself. */
function encodePaxPath(entryPath: string): Buffer {
  const record = ` path=${entryPath}\n`;
  const recordLength = Buffer.byteLength(record);
  let length = recordLength;
  while (length !== recordLength + String(length).length) {
    length = recordLength + String(length).length;
  }
  return Buffer.from(`${length}${record}`);
}

/** The header blocks of one entry: an optional PAX path record, then the entry itself. */
function* encodeEntryHeaders(
  entryPath: string,
  type: '0' | '5',
  stat: fs.Stats,
  size: number
): Generator<Buffer> {
  if (size > MAX_OCTAL_SIZE) {
    throw new Error(`file is too large to archive: ${entryPath}`);
  }
  const mtime = Math.max(0, Math.floor(stat.mtimeMs / 1000));
  // Owner can always read and write; group and other can never write.
  const mode = ((stat.mode & 0o7777) | 0o600) & ~0o022;

  // The plain name field holds only 100 bytes and has no declared encoding.
  if (Buffer.byteLength(entryPath) > NAME_SIZE || /[^\x20-\x7e]/u.test(entryPath)) {
    const pax = encodePaxPath(entryPath);
    yield encodeHeader('PaxHeader', 'x', 0o644, pax.length, mtime);
    yield pax;
    yield blockPadding(pax.length);
  }
  yield encodeHeader(entryPath, type, mode, size, mtime);
}

/**
 * One file as a tar entry, read in bounded chunks so that a large file is
 * never held in memory whole: gzip consumes each chunk before the next read.
 */
function* encodeFile(entryPath: string, absolutePath: string): Generator<Buffer> {
  const fd = fs.openSync(absolutePath, 'r');
  try {
    // Size the entry from the open descriptor, so the header and the bytes
    // that follow describe the same file even if the path is replaced.
    const stat = fs.fstatSync(fd);
    if (!stat.isFile()) {
      return;
    }
    const size = stat.size;
    yield* encodeEntryHeaders(entryPath, '0', stat, size);

    let remaining = size;
    while (remaining > 0) {
      // A fresh buffer per chunk: the stream may still hold the previous one.
      const chunk = Buffer.allocUnsafe(Math.min(READ_CHUNK_SIZE, remaining));
      const bytesRead = fs.readSync(fd, chunk, 0, chunk.length, null);
      if (bytesRead === 0) {
        // The header already promised `size` bytes; a short body would corrupt
        // every entry after it.
        throw new Error(`file shrank while it was being archived: ${entryPath}`);
      }
      remaining -= bytesRead;
      yield bytesRead === chunk.length ? chunk : chunk.subarray(0, bytesRead);
    }
    yield blockPadding(size);
  } finally {
    fs.closeSync(fd);
  }
}

function* encodePath(rootDir: string, relativePath: string): Generator<Buffer> {
  const absolutePath = path.join(rootDir, relativePath);
  // stat, not lstat: symlinks are archived as the content they point at.
  const stat = fs.statSync(absolutePath);

  if (stat.isDirectory()) {
    // `git ls-files` lists submodules and nested repositories as directories.
    const directory = relativePath.replace(/\/+$/u, '');
    yield* encodeEntryHeaders(`${directory}/`, '5', stat, 0);
    for (const name of fs.readdirSync(absolutePath)) {
      yield* encodePath(rootDir, `${directory}/${name}`);
    }
  } else if (stat.isFile()) {
    yield* encodeFile(relativePath, absolutePath);
  }
}

function* encodeArchive(rootDir: string, files: string[]): Generator<Buffer> {
  for (const file of files) {
    yield* encodePath(rootDir, file);
  }
  yield Buffer.alloc(BLOCK_SIZE * 2);
}

/**
 * Build a gzipped tarball of `files` (`/`-separated, relative to `rootDir`).
 *
 * Create-only and deliberately small, so that installing the SDK does not pull
 * in a tar library for one helper. Files are read one at a time, in chunks of
 * at most 64 KiB; the compressed archive itself is returned in memory.
 */
export async function createTarGz(rootDir: string, files: string[]): Promise<Buffer> {
  const chunks: Buffer[] = [];
  await pipeline(Readable.from(encodeArchive(rootDir, files)), createGzip(), async (gzipped) => {
    for await (const chunk of gzipped) {
      chunks.push(chunk as Buffer);
    }
  });
  return Buffer.concat(chunks);
}
