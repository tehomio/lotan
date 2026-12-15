import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const guard = fileURLToPath(new URL('../stock-test-inputs/loopback-guard.mjs', import.meta.url));

function runGuarded(source: string) {
  const result = spawnSync(process.execPath, ['--import', guard, '--input-type=module', '-e', source], {
    encoding: 'utf8',
    env: { PATH: process.env.PATH },
    timeout: 30_000,
  });
  return { status: result.status, stderr: result.stderr, stdout: result.stdout };
}

test('loopback connects are allowed and the guard reports itself armed', () => {
  const run = runGuarded(`
    import net from 'node:net';
    const server = net.createServer((socket) => socket.end('ok'));
    await new Promise((done) => server.listen(0, '127.0.0.1', done));
    const reply = await new Promise((done, fail) => {
      let text = '';
      net.connect({ host: 'localhost', port: server.address().port })
        .on('data', (chunk) => { text += chunk; }).on('end', () => done(text)).on('error', fail);
    });
    server.close();
    console.log(reply, globalThis[Symbol.for('lotan.loopbackGuard')].armed);
  `);
  assert.equal(run.status, 0, run.stderr);
  assert.equal(run.stdout.trim(), 'ok true');
});

const escapes: [string, string][] = [
  ['a caught non-loopback TCP connect', `import net from 'node:net'; try { net.connect(443, '192.0.2.1'); } catch {}`],
  ['a caught non-loopback fetch', `await fetch('https://example.invalid/').catch(() => {});`],
  ['a caught DNS lookup of a public name', `import dns from 'node:dns/promises'; await dns.lookup('example.invalid').catch(() => {});`],
  ['a caught DNS resolver query', `import dns from 'node:dns'; try { new dns.Resolver().resolveTxt('example.invalid', () => {}); } catch {}`],
  ['a caught child process start', `import { spawn } from 'node:child_process'; try { spawn('true'); } catch {}`],
  ['a caught worker thread start', `import { Worker } from 'node:worker_threads'; try { new Worker('0', { eval: true }); } catch {}`],
  ['a non-loopback attempt followed by an explicit zero exit', `import net from 'node:net'; try { net.connect(80, '198.51.100.1'); } catch {} process.exit(0);`],
];

for (const [name, source] of escapes) {
  test(`${name} fails the run`, () => {
    const run = runGuarded(source);
    assert.equal(run.status, 1, run.stderr);
    assert.match(run.stderr, /loopback-guard: refused /);
    assert.match(run.stderr, /failing the run/);
  });
}
