import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import test from 'node:test';

const script = resolve('stock-test-inputs/run-public-selection.sh');

test('successful stock selection run removes only its scratch directory', async () => {
  const parent = await mkdtemp(join(tmpdir(), 'lotan-cleanup-test-'));
  try {
    const stubDir = join(parent, 'bin');
    const scratchParent = join(parent, 'scratch');
    await mkdir(stubDir);
    await mkdir(scratchParent);
    const stub = join(stubDir, 'npm');
    await writeFile(stub, '#!/bin/sh\nexit 0\n', { mode: 0o755 });
    const bundle = join(parent, 'bundle');
    const repo = join(parent, 'repo');
    await mkdir(join(repo, '.shachar/harness/pi/extensions/lotan'), { recursive: true });
    await mkdir(join(repo, 'internal/usage/testdata'), { recursive: true });
    await writeFile(join(repo, '.shachar/harness/pi/extensions/lotan/index.js'), 'stub');
    await writeFile(join(repo, 'internal/usage/testdata/snapshot-v1.json'), '{}');
    await writeFile(bundle, 'stub');
    const git = join(stubDir, 'git');
    await writeFile(git, `#!/bin/sh\nprintf '%s\\n' '${repo}'\n`, { mode: 0o755 });
    const unshare = join(stubDir, 'unshare');
    await writeFile(unshare, '#!/bin/sh\necho unavailable >&2\nexit 1\n', { mode: 0o755 });
    const node = join(stubDir, 'node');
    await writeFile(node, '#!/bin/sh\nexit 0\n', { mode: 0o755 });
    const env = join(stubDir, 'env');
    await writeFile(env, '#!/bin/sh\nexit 0\n', { mode: 0o755 });
    const result = spawnSync('bash', [script], {
      encoding: 'utf8',
      env: { PATH: `${stubDir}:/usr/bin:/bin`, TMPDIR: scratchParent },
    });
    assert.equal(result.status, 0, result.stderr || result.stdout);
    assert.deepEqual(await readdir(scratchParent), []);
  } finally {
    await rm(parent, { recursive: true, force: true });
  }
});
