import { constants } from 'node:fs';
import { open, stat } from 'node:fs/promises';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { decodeSnapshot, type Snapshot } from './snapshot.ts';

const LIMIT = 65536;
/** The private roots holding usage.json, in lookup order. */
const PRIVATE_ROOTS = ['.lotan', '.shachar'] as const;

/** The snapshot does not exist (as opposed to null: present or not, but unusable). */
export const SNAPSHOT_ABSENT: unique symbol = Symbol('lotan.snapshot.absent');

const missing = (error: unknown): boolean => typeof error === 'object' && error !== null && (error as { code?: unknown }).code === 'ENOENT';

/**
 * Read the private snapshot (~/.lotan/usage.json, else ~/.shachar/usage.json while ~/.lotan does
 * not exist) without following either managed path component.
 */
export async function readSnapshot(now: number, home: string = homedir()): Promise<Snapshot | null | typeof SNAPSHOT_ABSENT> {
  if (process.platform !== 'linux' || typeof process.getuid !== 'function') return null;
  let dir: Awaited<ReturnType<typeof open>> | undefined;
  let file: Awaited<ReturnType<typeof open>> | undefined;
  try {
    // ~/.lotan is the private root; the pre-Lotan ~/.shachar is read only while ~/.lotan is absent.
    for (const root of PRIVATE_ROOTS) {
      try {
        dir = await open(join(home, root), constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
        break;
      } catch (error) {
        if (!missing(error)) return null;
      }
    }
    if (dir === undefined) return SNAPSHOT_ABSENT;
    const parent = await dir.stat();
    if (!parent.isDirectory() || parent.uid !== process.getuid() || (parent.mode & 0o077) !== 0) return null;
    // The proc fd anchors the lookup to the opened directory even if it is renamed.
    const anchor = `/proc/self/fd/${dir.fd}`;
    try {
      file = await open(`${anchor}/usage.json`, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    } catch (error) {
      if (!missing(error)) return null;
      // Absent only while the anchor still resolves; without /proc the ENOENT proves nothing.
      return (await stat(anchor).then(anchored => anchored.isDirectory(), () => false)) ? SNAPSHOT_ABSENT : null;
    }
    const before = await file.stat();
    if (!before.isFile() || before.uid !== process.getuid() || before.nlink !== 1 || (before.mode & 0o777) !== 0o600 || before.size > LIMIT) return null;
    const buffer = Buffer.alloc(LIMIT + 1);
    let length = 0;
    while (length < buffer.length) {
      const { bytesRead } = await file.read(buffer, length, buffer.length - length, length);
      if (!bytesRead) break;
      length += bytesRead;
    }
    const after = await file.stat();
    if (length > LIMIT || length !== before.size || after.size !== before.size || after.uid !== before.uid || after.nlink !== 1 || after.mode !== before.mode || after.mtimeMs !== before.mtimeMs || after.ctimeMs !== before.ctimeMs) return null;
    return decodeSnapshot(buffer.subarray(0, length), now);
  } catch {
    return null;
  } finally {
    await file?.close().catch(() => {});
    await dir?.close().catch(() => {});
  }
}
