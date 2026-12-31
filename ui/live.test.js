import assert from 'node:assert/strict';
import { PassThrough } from 'node:stream';
import test from 'node:test';
import { setImmediate as settle } from 'node:timers/promises';
import { followOffers } from './src/live.js';

const namespace = 'example.test';
const changed = namespace + '.releases.changed';

function fixture(t) {
  const events = new PassThrough({ objectMode: true });
  const owner = new AbortController();
  const calls = [];
  const offers = [];
  const client = {
    events({ types, signal }) {
      assert.equal(signal, owner.signal);
      assert.ok(types.includes(changed));
      signal.addEventListener('abort', () => events.end(), { once: true });
      return events;
    },
    transport: {
      call(route, body, signal) {
        const reply = Promise.withResolvers();
        calls.push({ route, body, signal, ...reply });
        return reply.promise;
      },
    },
  };
  t.after(() => owner.abort());
  const refresh = followOffers(
    { client, namespace, signal: owner.signal },
    (value) => offers.push(value),
  );
  return { events, calls, offers, owner, refresh };
}

test('only subscribed PCL changes trigger fresh authorized reads', async (t) => {
  const { events, calls, offers, owner } = fixture(t);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].route.method, 'GET');
  assert.equal(calls[0].route.path, '/api/v1/modules/example.test/updates');
  assert.equal(calls[0].route.anonymous, false);
  assert.equal(calls[0].signal, owner.signal);
  calls[0].resolve({});
  events.write({ type: 'other.releases.changed' });
  await settle();
  assert.equal(calls.length, 1);
  for (const type of [
    changed,
    'com.prusa.connect.stream.continuity.lost',
    'com.prusa.connect.device.record.changed',
    'com.prusa.connect.device.presence.changed',
  ]) {
    const before = calls.length;
    events.write({ type, payload: { shouldBeIgnored: true } });
    await settle();
    assert.equal(calls.length, before + 1);
    calls.at(-1).resolve({ printer: before });
    await settle();
    assert.deepEqual(offers.at(-1), { printer: before });
  }
});

test('continuous events apply every completed read and queue just one follow-up', async (t) => {
  const { events, calls, offers, owner, refresh } = fixture(t);
  for (let i = 0; i < 25; i++) {
    for (let j = 0; j < 5; j++) events.write({ type: changed });
    await settle();
    assert.equal(calls.length, i + 1);
    calls[i].resolve({ printer: i });
    await settle();
    assert.equal(offers.length, i + 1);
    assert.deepEqual(offers.at(-1), { printer: i });
    assert.equal(calls.length, i + 2);
  }
  owner.abort();
  calls.at(-1).resolve({ stale: true });
  await settle();
  await refresh();
  assert.equal(calls.length, 26);
  assert.equal(offers.length, 25);
});

test('an empty catalog clears prior offers until the recovery event', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { calls, offers, events } = fixture(t);
  const available = { printer: { target: '9.2.0' } };
  calls[0].resolve(available);
  await settle();
  events.write({ type: changed });
  await settle();
  calls[1].resolve({});
  await settle();
  assert.deepEqual(offers.at(-1), {});
  t.mock.timers.tick(60_000);
  assert.equal(calls.length, 2);
  events.write({ type: changed });
  await settle();
  calls[2].resolve(available);
  await settle();
  assert.deepEqual(offers, [available, {}, available]);
});

test('a failed read retries without a new event or erasing the last good snapshot', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { calls, offers, events, owner } = fixture(t);
  calls[0].resolve({ printer: 1 });
  await settle();
  events.write({ type: changed });
  await settle();
  calls[1].reject(new Error('503'));
  await settle();
  assert.deepEqual(offers, [{ printer: 1 }]);
  t.mock.timers.tick(1000);
  assert.equal(calls.length, 3);
  calls[2].resolve({ printer: 2 });
  await settle();
  assert.deepEqual(offers.at(-1), { printer: 2 });
  events.write({ type: changed });
  await settle();
  calls[3].reject(new Error('503'));
  await settle();
  owner.abort();
  t.mock.timers.tick(30000);
  assert.equal(calls.length, 4);
});
