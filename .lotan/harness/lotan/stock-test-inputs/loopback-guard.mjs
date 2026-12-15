// Loopback-only transport guard for the stock selection proof, loaded with `node --import`.
// It refuses every socket, DNS, UDP, child-process and worker path that could reach a
// non-loopback peer or escape this preload, records each attempt, and forces a non-zero
// exit when any was made, even if the caller caught the error. It self-probes on load and
// exits with a prerequisite diagnostic when it cannot prove it is armed. It guards against
// transport by ordinary module code; it is not a sandbox against code using native bindings.
import childProcess from 'node:child_process';
import dgram from 'node:dgram';
import dns from 'node:dns';
import dnsPromises from 'node:dns/promises';
import { syncBuiltinESMExports } from 'node:module';
import net from 'node:net';
import workerThreads from 'node:worker_threads';

const CODE = 'ERR_LOOPBACK_GUARD';
const violations = [];
let probing = true;
const loopback = new net.BlockList();
loopback.addSubnet('127.0.0.0', 8, 'ipv4');
loopback.addAddress('::1', 'ipv6');
loopback.addSubnet('::ffff:127.0.0.0', 104, 'ipv6');

function isLoopbackHost(host) {
  // net.Socket#connect defaults an absent host to localhost.
  if (host === undefined || host === null || host === '') return true;
  if (typeof host !== 'string') return false;
  const name = host.replace(/^\[(.*)\]$/, '$1').toLowerCase();
  if (name === 'localhost') return true;
  const family = net.isIP(name);
  return family !== 0 && loopback.check(name, family === 4 ? 'ipv4' : 'ipv6');
}

function refuse(what, target) {
  const message = `loopback-guard: refused ${what} to ${target}`;
  violations.push(message);
  if (!probing) process.stderr.write(`${message}\n`);
  return Object.assign(new Error(message), { code: CODE });
}

// Every TCP and TLS client path (net.connect, tls.connect, http(s), http2, fetch) ends in
// Socket#connect; unix-domain paths are local IPC and stay allowed.
function connectTarget(args) {
  let options = args[0];
  if (Array.isArray(options)) options = options[0];
  if (options !== null && typeof options === 'object') {
    return options.path ? undefined : { host: options.host, port: options.port };
  }
  if (typeof options === 'number' || (typeof options === 'string' && /^\d+$/.test(options))) {
    return { host: typeof args[1] === 'string' ? args[1] : undefined, port: options };
  }
  return undefined;
}

const originalConnect = net.Socket.prototype.connect;
net.Socket.prototype.connect = function guardedConnect(...args) {
  const target = connectTarget(args);
  if (target && !isLoopbackHost(target.host)) throw refuse('TCP connect', `${target.host}:${target.port}`);
  return originalConnect.apply(this, args);
};

function guardLookup(target, name) {
  const original = target[name];
  target[name] = function guardedLookup(host, ...rest) {
    if (!isLoopbackHost(host)) {
      const error = refuse(`DNS ${name}`, String(host));
      if (target === dnsPromises || target === dnsPromises.Resolver.prototype) return Promise.reject(error);
      throw error;
    }
    return original.call(this, host, ...rest);
  };
}

function refuseAll(target, name, what) {
  if (typeof target[name] !== 'function') return;
  const promised = target === dnsPromises || target === dnsPromises.Resolver.prototype;
  target[name] = function refused(first) {
    const error = refuse(what ?? `DNS ${name}`, String(first));
    if (promised) return Promise.reject(error);
    throw error;
  };
}

for (const target of [dns, dnsPromises]) {
  guardLookup(target, 'lookup');
  refuseAll(target, 'lookupService');
}
for (const target of [dns, dnsPromises, dns.Resolver.prototype, dnsPromises.Resolver.prototype]) {
  for (const name of Object.getOwnPropertyNames(target)) {
    if (/^(resolve|reverse)/.test(name)) refuseAll(target, name);
  }
}

// UDP is never needed by the stock proof; refuse it outright.
for (const name of ['send', 'connect']) refuseAll(dgram.Socket.prototype, name, `UDP ${name}`);

// A child process or worker thread would not run this preload, so neither may start.
for (const name of ['spawn', 'spawnSync', 'exec', 'execSync', 'execFile', 'execFileSync', 'fork']) {
  refuseAll(childProcess, name, `child_process.${name}`);
}
refuseAll(childProcess.ChildProcess.prototype, 'spawn', 'ChildProcess#spawn');
workerThreads.Worker = class RefusedWorker {
  constructor(filename) {
    throw refuse('worker thread', String(filename));
  }
};
syncBuiltinESMExports();

process.on('exit', () => {
  if (violations.length === 0) return;
  process.stderr.write(`loopback-guard: ${violations.length} non-loopback or escaping attempt(s); failing the run\n`);
  process.exitCode = 1;
});

// Self-probe: each refused path must throw the guard error, and loopback must not be refused.
async function probe() {
  const refusedSync = [
    () => net.connect({ host: '192.0.2.1', port: 9 }),
    () => net.connect(9, 'example.invalid'),
    () => dns.lookup('example.invalid', () => {}),
    () => {
      const socket = dgram.createSocket('udp4');
      try {
        socket.send('x', 9, '192.0.2.1');
      } finally {
        socket.close();
      }
    },
    () => childProcess.spawn('true'),
    () => new workerThreads.Worker('0', { eval: true }),
  ];
  for (const attempt of refusedSync) {
    try {
      attempt();
      return 'a non-loopback attempt was not refused';
    } catch (error) {
      if (error?.code !== CODE) return `unexpected probe error: ${error?.message}`;
    }
  }
  for (const attempt of [() => fetch('http://192.0.2.1/'), () => dnsPromises.resolve4('example.invalid')]) {
    const outcome = await attempt().then(() => undefined, (error) => error);
    const cause = outcome?.cause ?? outcome;
    if (cause?.code !== CODE) return `async non-loopback attempt was not refused: ${outcome?.message}`;
  }
  // The guard must not refuse loopback itself; the peer may be absent (or lo down in a
  // fresh network namespace), so only the synchronous guard decision is probed.
  try {
    net.connect({ host: '127.0.0.1', port: 9 }).on('error', () => {}).destroy();
  } catch (error) {
    return `loopback connect was refused: ${error?.message}`;
  }
  return undefined;
}

const failure = await probe();
violations.length = 0;
probing = false;
if (failure) {
  process.stderr.write(`loopback-guard prerequisite: cannot establish loopback-only transport: ${failure}\n`);
  process.exit(1);
}
Object.defineProperty(globalThis, Symbol.for('lotan.loopbackGuard'), {
  value: Object.freeze({ armed: true, violations: () => [...violations] }),
});
