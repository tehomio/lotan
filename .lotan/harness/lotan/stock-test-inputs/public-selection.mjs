// Run only under loopback-guard.mjs (optionally also in a network namespace) with a
// fresh, private HOME and agent directory.
// Exercise public stock commands and the installed Lotan status together.
import assert from 'node:assert/strict';
import { mkdir, readdir, readFile, readlink, realpath, stat, writeFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const root = process.env.LOTAN_STOCK_ROOT;
if (!root || !process.env.HOME || !process.env.PI_CODING_AGENT_DIR) {
  throw new Error('isolated stock scratch, HOME and PI_CODING_AGENT_DIR are required');
}
const agentDir = process.env.PI_CODING_AGENT_DIR;
const allowed = new Set(['HOME', 'PI_CODING_AGENT_DIR', 'LOTAN_STOCK_ROOT', 'LOTAN_PARENT_NETNS', 'LOTAN_BUNDLE', 'LOTAN_VECTOR', 'PATH']);
assert.ok(Object.keys(process.env).every((key) => allowed.has(key)), 'environment must be allowlisted');
const guard = globalThis[Symbol.for('lotan.loopbackGuard')];
assert.equal(guard?.armed, true, 'stock must run under the armed loopback-only guard');
if (process.env.LOTAN_PARENT_NETNS !== undefined) {
  assert.match(process.env.LOTAN_PARENT_NETNS, /^net:\[\d+\]$/, 'parent network namespace must be well-formed');
  assert.notEqual(await readlink('/proc/self/ns/net'), process.env.LOTAN_PARENT_NETNS,
    'stock must run in a separate network namespace');
}
assert.equal(await realpath(agentDir), resolve(process.env.HOME, 'agent'));
for (const dir of [process.env.HOME, agentDir]) {
  const info = await stat(dir);
  assert.ok(info.isDirectory() && info.uid === process.getuid() && (info.mode & 0o077) === 0,
    'scratch directories must be owner-private');
}
assert.deepEqual(await readdir(process.env.HOME), ['agent'], 'HOME must be fresh');
assert.deepEqual(await readdir(agentDir), [], 'agent directory must be fresh');
const sdk = await import(pathToFileURL(resolve(root, 'node_modules/@earendil-works/pi-coding-agent/dist/index.js')));
const loader = new sdk.DefaultResourceLoader({
  cwd: process.env.HOME,
  agentDir,
  additionalExtensionPaths: [resolve(root, 'node_modules/pi-multi-pass/extensions/multi-sub.ts')],
  noSkills: true,
  noPromptTemplates: true,
  noThemes: true,
  noContextFiles: true,
});
await loader.reload();
const { session, extensionsResult } = await sdk.createAgentSession({
  cwd: process.env.HOME,
  agentDir,
  resourceLoader: loader,
  sessionManager: sdk.SessionManager.inMemory(),
  noTools: 'all',
});
const notifications = [];
const errors = [];
await session.bindExtensions({
  mode: 'interactive',
  uiContext: {
    notify: (message) => notifications.push(message),
    setStatus: () => {},
    setWidget: () => {},
    setWorkingMessage: () => {},
    setTitle: () => {},
    onTerminalInput: () => () => {},
  },
  onError: (error) => errors.push(error),
});
try {
  assert.equal(extensionsResult.errors.length, 0, 'stock extension must load');
  const before = session.model && { provider: session.model.provider, id: session.model.id };
  await session.prompt('/subs switch unknown-synthetic-provider');
  assert.deepEqual(errors, [], 'stock command must not raise an extension error');
  assert.ok(notifications.some((message) => message.includes('No authenticated subscriptions are available to switch')),
    'stock must reject a switch with no synthetic subscriptions');
  assert.deepEqual(session.model && { provider: session.model.provider, id: session.model.id }, before);
  console.log('stock /subs negative control: unknown provider did not change the public selector');
} finally {
  session.dispose();
}

// These are synthetic credentials in the already-validated scratch agent directory.
// The stock extension loads indexed subscriptions from multi-pass.json and Pi's
// ordinary auth.json; long-lived fake tokens avoid refresh or provider traffic.
const credential = { type: 'oauth', access: 'synthetic-access', refresh: 'synthetic-refresh', expires: Date.now() + 86400000 };
await writeFile(resolve(agentDir, 'auth.json'), JSON.stringify({
  'anthropic-1': credential,
  'anthropic-2': credential,
  'openai-codex': credential,
  'openai-codex-2': credential,
}), { mode: 0o600 });
await writeFile(resolve(agentDir, 'multi-pass.json'), JSON.stringify({
  subscriptions: [{ provider: 'anthropic', index: 1 }, { provider: 'anthropic', index: 2 },
    { provider: 'openai-codex', index: 2 }],
  pools: [], chains: [], presets: [],
}), { mode: 0o600 });

// Start from the producer's canonical vector and use the exact public selector
// registered by the stock fixture for the first synthetic Claude account.
const snapshot = JSON.parse(await readFile(process.env.LOTAN_VECTOR, 'utf8'));
snapshot.rotations[0].members[0].accountId = 'anthropic-1';
snapshot.rotations[0].members[0].piProvider = 'anthropic-1';
await mkdir(resolve(process.env.HOME, '.shachar'), { mode: 0o700 });
await writeFile(resolve(process.env.HOME, '.shachar/usage.json'), JSON.stringify(snapshot), { mode: 0o600 });

async function createStockSession() {
  const resources = new sdk.DefaultResourceLoader({
    cwd: process.env.HOME, agentDir,
    additionalExtensionPaths: [resolve(root, 'node_modules/pi-multi-pass/extensions/multi-sub.ts'), process.env.LOTAN_BUNDLE],
    noSkills: true, noPromptTemplates: true, noThemes: true, noContextFiles: true,
  });
  await resources.reload();
  const result = await sdk.createAgentSession({
    cwd: process.env.HOME, agentDir, resourceLoader: resources,
    sessionManager: sdk.SessionManager.inMemory(), noTools: 'all',
  });
  assert.equal(result.extensionsResult.errors.length, 0, 'stock extension must load with synthetic subscriptions');
  const sessionErrors = [];
  let status;
  await result.session.bindExtensions({
    mode: 'interactive',
    uiContext: {
      notify: () => {}, setStatus: (key, value) => { if (key === 'lotan') status = value; }, setWidget: () => {},
      setWorkingMessage: () => {}, setTitle: () => {}, onTerminalInput: () => () => {},
    },
    onError: (error) => sessionErrors.push(error),
  });
  return { session: result.session, errors: sessionErrors, status: () => status };
}

async function expectRows(instance, expected) {
  const deadline = Date.now() + 5000;
  while (Date.now() < deadline) {
    const line = instance.status();
    if (line && expected.test(line)) return;
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  assert.fail(`unexpected Lotan rows: ${instance.status()}`);
}

const switched = await createStockSession();
const control = await createStockSession();
try {
  const initial = switched.session.modelRuntime.getModels('anthropic-1')[0];
  assert.ok(initial, 'stock must register a model for synthetic anthropic-1');
  assert.ok(control.session.modelRuntime.getModel('anthropic-1', initial.id));
  await switched.session.setModel(initial);
  await control.session.setModel(control.session.modelRuntime.getModel('anthropic-1', initial.id));
  const selector = (s) => ({ provider: s.model?.provider, id: s.model?.id });
  assert.deepEqual(selector(switched.session), { provider: 'anthropic-1', id: initial.id });
  await expectRows(switched, /^\*A:43@/);
  await expectRows(control, /^\*A:43@/);
  await switched.session.prompt('/subs switch anthropic-2');
  assert.deepEqual(switched.errors, [], 'stock switch must not raise an extension error');
  assert.deepEqual(selector(switched.session), { provider: 'anthropic-2', id: initial.id },
    'stock /subs switch must change the public provider but retain the model ID');
  assert.deepEqual(selector(control.session), { provider: 'anthropic-1', id: initial.id },
    'switching one session must not change the unswitched session');
  await expectRows(switched, /^\*A:-\/63@/);
  await expectRows(control, /^\*A:43@/);
  assert.deepEqual(control.errors, []);
  console.log('stock Claude positive: anthropic-1 -> anthropic-2 retained the model ID; Lotan promoted B only in switched session');
} finally {
  switched.session.dispose();
  control.session.dispose();
}

const codexSwitched = await createStockSession();
const codexControl = await createStockSession();
try {
  const initial = codexSwitched.session.modelRuntime.getModels('openai-codex')[0];
  assert.ok(initial, 'stock must register a model for synthetic openai-codex');
  const controlModel = codexControl.session.modelRuntime.getModel('openai-codex', initial.id);
  assert.ok(controlModel);
  await codexSwitched.session.setModel(initial);
  await codexControl.session.setModel(controlModel);
  const selector = (s) => ({ provider: s.model?.provider, id: s.model?.id });
  assert.deepEqual(selector(codexSwitched.session), { provider: 'openai-codex', id: initial.id });
  await expectRows(codexSwitched, /^\*O:88@/);
  await expectRows(codexControl, /^\*O:88@/);
  await codexSwitched.session.prompt('/subs switch openai-codex-2');
  assert.deepEqual(codexSwitched.errors, [], 'stock switch must not raise an extension error');
  assert.deepEqual(selector(codexSwitched.session), { provider: 'openai-codex-2', id: initial.id },
    'stock Codex switch must change the public provider but retain the model ID');
  assert.deepEqual(selector(codexControl.session), { provider: 'openai-codex', id: initial.id },
    'switching one session must not change the unswitched session');
  await expectRows(codexSwitched, /^\*O:100@/);
  await expectRows(codexControl, /^\*O:88@/);
  assert.deepEqual(codexControl.errors, []);
  console.log('stock Codex positive: openai-codex -> openai-codex-2 retained the model ID; Lotan promoted B only in switched session');

  snapshot.rotations[1].members[0].piProvider = 'unknown-synthetic';
  await writeFile(resolve(process.env.HOME, '.shachar/usage.json'), JSON.stringify(snapshot), { mode: 0o600 });
  await codexSwitched.session.prompt('/subs switch openai-codex');
  await expectRows(codexSwitched, /^[^*]+$/);
  snapshot.rotations[0].members[0].piProvider = 'openai-codex-2';
  await writeFile(resolve(process.env.HOME, '.shachar/usage.json'), JSON.stringify(snapshot), { mode: 0o600 });
  await codexSwitched.session.prompt('/subs switch openai-codex-2');
  await expectRows(codexSwitched, /^[^*]+$/);
  assert.deepEqual(codexSwitched.errors, []);
  console.log('stock controls: unknown and ambiguous selectors have no Lotan active marker');
} finally {
  codexSwitched.session.dispose();
  codexControl.session.dispose();
}

assert.deepEqual(guard.violations(), [], 'stock must make no non-loopback or escaping transport attempt');
