import assert from 'node:assert/strict';
import { PassThrough } from 'node:stream';
import test from 'node:test';
import { setImmediate as settle } from 'node:timers/promises';
import { followUpgrades } from './src/progress.js';

const namespace = 'example.test';
const changed = namespace + '.upgrade.changed';
const prefix = 'com.prusa.connect.device.transfer.';
const attempt = 'confirmed';
const transfer = 'target-transfer';

function session(t, initial = {}, items = [], onPost) {
  const events = new PassThrough({ objectMode: true });
  const owner = new AbortController();
  const jobs = structuredClone(initial);
  const posts = [];
  const reads = [];
  const updates = { offers: { one: { target: '9.2.0' } }, running: {}, errors: {} };
  const client = {
    events({ types, signal }) {
      assert.equal(signal, owner.signal);
      for (const type of [changed, prefix + 'settled', prefix + 'progressed']) {
        assert.ok(types.includes(type));
      }
      signal.addEventListener('abort', () => events.end(), { once: true });
      return events;
    },
    transport: {
      async call(route, request, signal) {
        assert.equal(signal, owner.signal);
        assert.equal(route.anonymous, false);
        if (route.method === 'GET') {
          reads.push(route.path);
          return structuredClone(jobs);
        }
        posts.push(request);
        onPost?.(jobs, request);
        const { id, step } = request.path;
        if (!step) {
          jobs[id] = { phase: 'downloading', attempt };
        } else if (step === 'copy') {
          jobs[id] = {
            phase: 'uploading',
            attempt: request.body.attempt,
            transfer: id === 'one' ? transfer : id + '-file',
          };
        } else {
          jobs[id].phase = 'installing';
        }
        return {};
      },
    },
    async listDeviceTransfers({ path }, signal) {
      if (typeof items === 'function') return items(path.device_id, signal);
      assert.equal(path.device_id, 'one');
      return { items };
    },
  };
  const upgrade = followUpgrades({ client, namespace, signal: owner.signal }, updates, () => {});
  t.after(() => owner.abort());
  const emit = (type = changed, payload = {}) => events.write({ type, payload });
  return { updates, jobs, posts, reads, emit, upgrade, owner };
}

test('one confirmation advances on matching events and clears on verified completion', async (t) => {
  const record = { transfer_id: transfer, bytes_sent: 1, bytes_total: 10, state: 'sending' };
  const { updates, jobs, posts, reads, emit, upgrade } = session(t, {}, [record]);
  await settle();
  await Promise.all([upgrade('one', updates.offers.one), upgrade('one', updates.offers.one)]);
  await settle();
  assert.equal(posts.length, 1);
  jobs.one.percent = 43;
  emit();
  await settle();
  assert.equal(updates.running.one.percent, 43);
  jobs.one.phase = 'ready';
  emit();
  emit();
  await settle();
  assert.deepEqual(posts[1], { path: { id: 'one', step: 'copy' }, body: { attempt } });
  assert.equal(updates.running.one.phase, 'uploading');
  assert.equal(updates.running.one.percent, 10);
  const count = reads.length;
  emit(prefix + 'progressed', { ...record, bytes_sent: 7 });
  emit(prefix + 'progressed', { ...record, bytes_sent: 4 });
  emit(prefix + 'settled', { transfer_id: 'unrelated', state: 'done' });
  await settle();
  assert.equal(reads.length, count);
  assert.equal(updates.running.one.percent, 70);
  assert.equal(posts.length, 2);
  for (let i = 0; i < 3; i++) emit(prefix + 'settled', { transfer_id: transfer, state: 'done' });
  await settle();
  assert.equal(posts.length, 3);
  assert.deepEqual(posts[2], { path: { id: 'one', step: 'install' }, body: { attempt } });
  assert.equal(updates.running.one.phase, 'installing');
  jobs.one.phase = 'waiting';
  emit('com.prusa.connect.device.departed');
  await settle();
  assert.equal(updates.running.one.phase, 'waiting');
  delete jobs.one;
  emit('com.prusa.connect.device.arrived');
  await settle();
  assert.deepEqual(updates.running, {});
  assert.deepEqual(updates.offers, {});
});

test('a new tab restores a transfer and reconciles missed settlement', async (t) => {
  const items = [{ transfer_id: transfer, bytes_sent: 3, bytes_total: 4, state: 'sending' }];
  const { updates, posts, emit } = session(t, { one: { attempt, transfer, phase: 'uploading' } }, items);
  await settle();
  assert.equal(updates.running.one.percent, 75);
  assert.deepEqual(posts, []);
  items[0].state = 'done';
  emit('com.prusa.connect.stream.continuity.lost');
  await settle();
  assert.equal(posts.length, 1);
  assert.equal(posts[0].path.step, 'install');
  assert.equal(updates.running.one.phase, 'installing');
});

test('a slow or failing history lookup only delays its own printer', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const slow = Promise.withResolvers();
  const initial = {
    one: { attempt, phase: 'uploading', transfer },
    two: { attempt: 'another', phase: 'ready' },
  };
  const lookups = [];
  const { updates, posts, emit } = session(t, initial, (id) => {
    lookups.push(id);
    if (id === 'two') return { items: [{ transfer_id: 'two-file', state: 'sending' }] };
    if (lookups.length === 1) return slow.promise;
    return { items: [{ transfer_id: transfer, state: 'done' }] };
  });
  await settle();
  assert.deepEqual(posts.map((p) => p.path), [{ id: 'two', step: 'copy' }]);
  assert.equal(updates.running.two.phase, 'uploading');
  emit(prefix + 'progressed', { transfer_id: transfer, bytes_sent: 7, bytes_total: 10 });
  await settle();
  slow.reject(new Error('History unavailable'));
  await settle();
  assert.equal(updates.running.one.percent, 70);
  assert.equal(posts.length, 1);
  t.mock.timers.tick(1000);
  await settle();
  assert.deepEqual(lookups, ['one', 'two', 'one']);
  assert.deepEqual(posts[1], { path: { id: 'one', step: 'install' }, body: { attempt } });
  assert.equal(updates.running.one.phase, 'installing');
  assert.equal(updates.running.two.phase, 'uploading');
});

test('a late history response cannot advance a replacement transfer', async (t) => {
  const slow = Promise.withResolvers();
  const initial = { one: { attempt, transfer, phase: 'uploading' } };
  const { updates, posts, jobs, emit } = session(t, initial, () => {
    if (jobs.one.transfer === transfer) return slow.promise;
    return { items: [{ transfer_id: 'replacement', state: 'sending' }] };
  });
  await settle();
  jobs.one = { attempt: 'next', phase: 'uploading', transfer: 'replacement' };
  emit();
  await settle();
  assert.equal(updates.running.one.transfer, 'replacement');
  slow.resolve({ items: [{ transfer_id: transfer, state: 'done' }] });
  await settle();
  assert.deepEqual(posts, []);
  assert.equal(updates.running.one.phase, 'uploading');
});

test('returning after the command only observes the restart', async (t) => {
  const { updates, posts, emit } = session(t, { one: { attempt, transfer, phase: 'waiting' } });
  await settle();
  emit(prefix + 'settled', { transfer_id: transfer, state: 'done' });
  emit('com.prusa.connect.stream.continuity.lost');
  await settle();
  assert.equal(updates.running.one.phase, 'waiting');
  assert.deepEqual(posts, []);
});

test('an interrupted step prompts for a reload only if still necessary', async (t) => {
  const initial = { one: { attempt, transfer, phase: 'uploading' } };
  const { updates, posts, jobs, emit } = session(t, initial, [], () => {
    throw new Error('Connection interrupted');
  });
  await settle();
  emit();
  await settle();
  assert.equal(updates.errors.one, 'resume');
  assert.equal(posts.length, 1);
  jobs.one.phase = 'installing';
  emit();
  await settle();
  assert.deepEqual(updates.errors, {});
  assert.equal(updates.running.one.phase, 'installing');
  assert.equal(posts.length, 1);
});

test('a lost reply after installation starts never repeats the command', async (t) => {
  const initial = { one: { attempt, transfer, phase: 'uploading' } };
  const { updates, posts, emit } = session(t, initial, [], (jobs) => {
    jobs.one.phase = 'installing';
    throw new Error('Lost reply');
  });
  await settle();
  emit('com.prusa.connect.stream.continuity.lost');
  await settle();
  assert.equal(posts.length, 1);
  assert.equal(updates.running.one.phase, 'installing');
  assert.deepEqual(updates.errors, {});
});

test('a restored failure clears when the server removes the attempt', async (t) => {
  const { jobs, updates, emit, posts } = session(t, { one: { attempt, phase: 'failed', failure: 'expired' } });
  await settle();
  assert.equal(updates.errors.one, 'expired');
  delete jobs.one;
  emit();
  await settle();
  assert.deepEqual(updates.errors, {});
  assert.deepEqual(updates.running, {});
  assert.deepEqual(posts, []);
});
