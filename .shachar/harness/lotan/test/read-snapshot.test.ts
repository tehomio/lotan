import assert from 'node:assert/strict';
import { chmod, link, mkdir, mkdtemp, readFile, rename, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { readSnapshot, SNAPSHOT_ABSENT } from '../src/read-snapshot.ts';

const fixture = await readFile(new URL('../../../../internal/usage/testdata/snapshot-v1.json', import.meta.url));
const now = 1760000600000;

test('reads only a bounded owner-private regular snapshot without following links', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-reader-'));
  const dir = join(home, '.shachar'), leaf = join(dir, 'usage.json');
  try {
    assert.equal(await readSnapshot(now, home), SNAPSHOT_ABSENT);
    await mkdir(dir, { mode: 0o700 });
    assert.equal(await readSnapshot(now, home), SNAPSHOT_ABSENT);
    await writeFile(leaf, fixture, { mode: 0o600 });
    const read = await readSnapshot(now, home);
    assert.ok(read !== null && read !== SNAPSHOT_ABSENT);
    await chmod(leaf, 0o644);
    assert.equal(await readSnapshot(now, home), null);
    await chmod(leaf, 0o600);
    await chmod(dir, 0o755);
    assert.equal(await readSnapshot(now, home), null);
    await chmod(dir, 0o700);
    await writeFile(leaf, Buffer.alloc(65537));
    assert.equal(await readSnapshot(now, home), null);
    await writeFile(leaf, '{bad');
    assert.equal(await readSnapshot(now, home), null);
    await rm(leaf);
    await symlink(join(home, 'missing-target'), leaf);
    assert.strictEqual(await readSnapshot(now, home), null);
    await rm(leaf);
    await writeFile(join(home, 'decoy'), fixture, { mode: 0o600 });
    await symlink(join(home, 'decoy'), leaf);
    assert.strictEqual(await readSnapshot(now, home), null);
    await rm(leaf);
    await rename(dir, join(home, 'actual'));
    await symlink(join(home, 'actual'), dir);
    assert.equal(await readSnapshot(now, home), null);
  } finally { await rm(home, { recursive: true, force: true }); }
});

test('a present but expired or undecodable snapshot is null, never the absent sentinel', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-reader-'));
  const dir = join(home, '.shachar'), leaf = join(dir, 'usage.json');
  try {
    await mkdir(dir, { mode: 0o700 });
    await writeFile(leaf, fixture, { mode: 0o600 });
    assert.strictEqual(await readSnapshot(1759999999999, home), null);
    for (const body of ['{}', '{bad', '']) {
      await writeFile(leaf, body, { mode: 0o600 });
      assert.strictEqual(await readSnapshot(now, home), null, body);
    }
  } finally { await rm(home, { recursive: true, force: true }); }
});

test('a ~/.shachar that is not a directory or is a symlink is null, never the absent sentinel', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-reader-'));
  const dir = join(home, '.shachar');
  try {
    await writeFile(dir, 'not a directory');
    assert.strictEqual(await readSnapshot(now, home), null);
    await rm(dir);
    await mkdir(join(home, 'actual'), { mode: 0o700 });
    await writeFile(join(home, 'actual', 'usage.json'), fixture, { mode: 0o600 });
    await symlink(join(home, 'actual'), dir);
    assert.strictEqual(await readSnapshot(now, home), null);
  } finally { await rm(home, { recursive: true, force: true }); }
});

test('rejects a hard-linked leaf and any mode other than 0600', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-reader-'));
  const dir = join(home, '.shachar'), leaf = join(dir, 'usage.json'), other = join(home, 'other-name');
  try {
    await mkdir(dir, { mode: 0o700 });
    await writeFile(leaf, fixture, { mode: 0o600 });
    assert.ok(await readSnapshot(now, home));
    await link(leaf, other);
    assert.equal(await readSnapshot(now, home), null);
    await rm(other);
    assert.ok(await readSnapshot(now, home));
    for (const mode of [0o400, 0o700, 0o660]) {
      await chmod(leaf, mode);
      assert.equal(await readSnapshot(now, home), null, mode.toString(8));
    }
    await chmod(leaf, 0o600);
    assert.ok(await readSnapshot(now, home));
  } finally { await rm(home, { recursive: true, force: true }); }
});

test('~/.lotan/usage.json is read before ~/.shachar/usage.json, which is read only while ~/.lotan is absent', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-reader-'));
  try {
    await mkdir(join(home, '.shachar'), { mode: 0o700 });
    await writeFile(join(home, '.shachar', 'usage.json'), fixture, { mode: 0o600 });
    const legacy = await readSnapshot(now, home);
    assert.ok(legacy !== null && legacy !== SNAPSHOT_ABSENT);
    await mkdir(join(home, '.lotan'), { mode: 0o700 });
    assert.equal(await readSnapshot(now, home), SNAPSHOT_ABSENT);
    await writeFile(join(home, '.lotan', 'usage.json'), fixture, { mode: 0o600 });
    assert.deepEqual(await readSnapshot(now, home), legacy);
  } finally { await rm(home, { recursive: true, force: true }); }
});
