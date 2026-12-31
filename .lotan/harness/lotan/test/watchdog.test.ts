import test from 'node:test';
import assert from 'node:assert/strict';
import type { InFlightCall } from '../src/watchdog.ts';
import { Watchdog } from '../src/watchdog.ts';

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Stuck tool watchdog (R3)
test('watchdog fires callbacks at multiples of threshold', () => {
  const calls: Array<{ call: InFlightCall<unknown>; elapsedSeconds: number }> = [];
  let now = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: (call, elapsedSeconds) => {
      calls.push({ call, elapsedSeconds });
    },
    intervalMs: 30000,
    setInterval: (_fn, _ms) => {
      const handle = { unref: () => {} };
      return handle;
    },
  });

  watchdog.start();
  watchdog.begin('tool1', 'agent1', 'bash', undefined as unknown);

  // At t=30s, tick but no callback (0 < 60)
  now = 30000;
  watchdog.tick();
  assert.strictEqual(calls.length, 0, 'no callback at 30s');

  // At t=60s, tick and get callback (k=1)
  now = 60000;
  watchdog.tick();
  assert.strictEqual(calls.length, 1, 'callback at 60s');
  assert.strictEqual(calls[0].elapsedSeconds, 60);

  // At t=90s, tick but no new callback (k still 1)
  now = 90000;
  watchdog.tick();
  assert.strictEqual(calls.length, 1, 'no callback at 90s');

  // At t=120s, tick and get second callback (k=2)
  now = 120000;
  watchdog.tick();
  assert.strictEqual(calls.length, 2, 'callback at 120s');
  assert.strictEqual(calls[1].elapsedSeconds, 120);

  watchdog.stop();
});

test('watchdog tracks multiple calls independently', () => {
  const callbacks: Array<{ id: string; elapsedSeconds: number }> = [];
  let now = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: (call, elapsedSeconds) => {
      callbacks.push({ id: call.id, elapsedSeconds });
    },
  });

  watchdog.start();

  // Start two calls at different times
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);
  now = 20000;
  watchdog.begin('id2', 'agent2', 'tool2', undefined as unknown);

  // At t=60s: id1 fires (60s since start), id2 does not (40s since start)
  now = 60000;
  watchdog.tick();
  assert.strictEqual(callbacks.length, 1);
  assert.strictEqual(callbacks[0].id, 'id1');

  // At t=80s: id2 fires (60s since its start at t=20s)
  now = 80000;
  watchdog.tick();
  assert.strictEqual(callbacks.length, 2);
  assert.strictEqual(callbacks[1].id, 'id2');

  watchdog.stop();
});

test('end() removes call and returns it', () => {
  let now = 0;
  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: () => {},
  });

  watchdog.start();
  watchdog.begin('id1', 'agent1', 'tool1', 'data1' as unknown);

  now = 65000;
  watchdog.tick();

  const call = watchdog.end('id1');
  assert(call);
  assert.strictEqual(call.id, 'id1');
  assert.strictEqual(call.longRunning, true);

  // Verify the call is removed
  assert.strictEqual(watchdog.inFlight().length, 0);

  watchdog.stop();
});

test('end() stops firing callbacks after removal', () => {
  const callbacks: Array<{ id: string }> = [];
  let now = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: (call) => {
      callbacks.push({ id: call.id });
    },
  });

  watchdog.start();
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);

  // Fire once
  now = 65000;
  watchdog.tick();
  assert.strictEqual(callbacks.length, 1);

  // End the call
  watchdog.end('id1');

  // Advance past threshold again
  now = 130000;
  watchdog.tick();

  // No new callbacks should fire
  assert.strictEqual(callbacks.length, 1, 'callback should not fire after end()');

  watchdog.stop();
});

test('longestByAgentTool returns one entry per agent/tool pair with max elapsed', () => {
  let now = 0;
  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: () => {},
  });

  watchdog.start();

  // Start first call at t=0
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);
  
  // Start second call with same agent/tool at t=10s
  now = 10000;
  watchdog.begin('id2', 'agent1', 'tool1', undefined as unknown);

  // Start third call with different agent/tool at t=5s - wait, we need to go forward in time
  now = 20000;
  watchdog.begin('id3', 'agent2', 'tool2', undefined as unknown);

  const longest = watchdog.longestByAgentTool();
  assert.strictEqual(longest.length, 2, 'one entry per distinct agent/tool pair');

  const byKey = new Map(longest.map(e => [`${e.agent}|${e.tool}`, e]));
  assert(byKey.has('agent1|tool1'));
  assert(byKey.has('agent2|tool2'));

  // agent1/tool1 should pick id1 (started at t=0, so elapsed = now(20s) - 0 = 20s)
  // because it's the oldest/longest
  const agent1Tool1 = byKey.get('agent1|tool1')!;
  assert.strictEqual(agent1Tool1.call.id, 'id1');
  assert.strictEqual(agent1Tool1.elapsedSeconds, 20);

  // agent2/tool2 should pick id3 (started at t=20s, so elapsed = now(20s) - 20s = 0s)
  const agent2Tool2 = byKey.get('agent2|tool2')!;
  assert.strictEqual(agent2Tool2.call.id, 'id3');
  assert.strictEqual(agent2Tool2.elapsedSeconds, 0);

  watchdog.stop();
});

test('longestByAgentTool returns float elapsedSeconds and distinguishes max from first', () => {
  let now = 0;
  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: () => {},
  });

  watchdog.start();

  // Start first call at t=0
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);

  // Advance time to a fractional second (20.5s)
  now = 20500;
  const longest = watchdog.longestByAgentTool();
  assert.strictEqual(longest.length, 1);
  assert.strictEqual(longest[0].elapsedSeconds, 20.5, 'elapsedSeconds should be float, not floored');
  assert.strictEqual(longest[0].call.id, 'id1');

  // Start a second call with same agent/tool later
  watchdog.begin('id2', 'agent1', 'tool1', undefined as unknown);

  // Now advance time further: id1 has been running 30.5s, id2 has been running 10s
  now = 31000;
  const longest2 = watchdog.longestByAgentTool();
  assert.strictEqual(longest2.length, 1);
  assert.strictEqual(longest2[0].call.id, 'id1', 'should return the call with max elapsed time');
  assert.strictEqual(longest2[0].elapsedSeconds, 31, 'max elapsed time is 31s');

  watchdog.stop();
});

test('longestByAgentTool returns empty array when no calls in flight', () => {
  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => 0,
    onLongRunning: () => {},
  });

  watchdog.start();
  const longest = watchdog.longestByAgentTool();
  assert.strictEqual(longest.length, 0);

  watchdog.stop();
});

test('stop() clears the interval with the same handle', () => {
  const handle = { unref: () => {} };
  let clearedHandle: unknown = undefined;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => 0,
    onLongRunning: () => {},
    setInterval: () => handle,
    clearInterval: (h) => {
      clearedHandle = h;
    },
  });

  watchdog.start();
  assert.strictEqual(clearedHandle, undefined);

  watchdog.stop();
  assert.strictEqual(clearedHandle, handle, 'clearInterval should receive the same handle from setInterval');

  // Stopping again should be idempotent
  clearedHandle = undefined;
  watchdog.stop();
  assert.strictEqual(clearedHandle, undefined);
});

test('start() calls unref on the interval handle', () => {
  let unrefCalled = false;

  const handle = {
    unref: () => {
      unrefCalled = true;
    },
  };

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => 0,
    onLongRunning: () => {},
    setInterval: () => handle,
  });

  watchdog.start();
  assert.strictEqual(unrefCalled, true, 'unref should be called on the handle');

  watchdog.stop();
});

test('start() is idempotent', () => {
  let setIntervalCallCount = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => 0,
    onLongRunning: () => {},
    setInterval: () => {
      setIntervalCallCount++;
      return { unref: () => {} };
    },
  });

  watchdog.start();
  assert.strictEqual(setIntervalCallCount, 1);

  watchdog.start();
  assert.strictEqual(setIntervalCallCount, 1, 'setInterval should only be called once');

  watchdog.stop();
});

test('setInterval callback wiring ticks the watchdog', () => {
  const tickLog: Array<{ timestamp: number }> = [];
  let now = 0;
  let capturedCallback: (() => void) | undefined;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: () => {
      tickLog.push({ timestamp: now });
    },
    intervalMs: 30000,
    setInterval: (fn) => {
      capturedCallback = fn;
      return { unref: () => {} };
    },
  });

  watchdog.start();
  assert(capturedCallback, 'setInterval should be called and callback captured');

  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);

  // Simulate calling the captured callback at t=65s
  now = 65000;
  capturedCallback!();

  // The callback should have fired
  assert.strictEqual(tickLog.length, 1, 'callback should fire when interval callback is invoked');
  assert.strictEqual(tickLog[0].timestamp, 65000);

  watchdog.stop();
});

test('exactly ONE callback per tick even if several multiples crossed', () => {
  const callbackLog: Array<{ elapsedSeconds: number; fired: number }> = [];
  let now = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: (call, elapsedSeconds) => {
      callbackLog.push({ elapsedSeconds, fired: call.fired });
    },
  });

  watchdog.start();
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);

  // Jump from t=0 to t=130s in one tick
  // This crosses both the 60s threshold (k=1) and the 120s threshold (k=2)
  now = 130000;
  watchdog.tick();

  // Should have exactly ONE callback, not two
  assert.strictEqual(callbackLog.length, 1, 'only one callback should fire per tick');
  assert.strictEqual(callbackLog[0].elapsedSeconds, 130);
  assert.strictEqual(callbackLog[0].fired, 2, 'fired count should be 2 (two multiples crossed)');

  watchdog.stop();
});

test('callback exceptions are swallowed and other calls still fire', () => {
  const callbackLog: Array<{ id: string; error?: boolean }> = [];
  let now = 0;

  const watchdog = new Watchdog({
    thresholdSeconds: 60,
    now: () => now,
    onLongRunning: (call) => {
      if (call.id === 'id1') {
        callbackLog.push({ id: 'id1', error: true });
        throw new Error('test error');
      } else {
        callbackLog.push({ id: call.id, error: false });
      }
    },
  });

  watchdog.start();
  watchdog.begin('id1', 'agent1', 'tool1', undefined as unknown);
  watchdog.begin('id2', 'agent2', 'tool2', undefined as unknown);

  // Advance time past threshold
  now = 65000;
  // This should not throw even though id1's callback throws
  watchdog.tick();

  // Both callbacks should have been attempted
  assert.strictEqual(callbackLog.length, 2, 'both callbacks should have fired');
  assert.strictEqual(callbackLog[0].id, 'id1');
  assert.strictEqual(callbackLog[0].error, true);
  assert.strictEqual(callbackLog[1].id, 'id2');
  assert.strictEqual(callbackLog[1].error, false, 'id2 callback should succeed after id1 throws');

  watchdog.stop();
});

