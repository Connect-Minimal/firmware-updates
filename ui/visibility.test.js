import assert from 'node:assert/strict';
import test from 'node:test';
import { available } from './src/visibility.js';

const update = { model: 'COREONE', installed: '8.0.3+17231', target: '9.2.0' };
const printer = {
  connected: true,
  profile_matched: true,
  model: update.model,
  firmware: update.installed,
  actions: ['observe', 'operate', 'configure'],
  verbs: ['core.command.flash'],
  state: { '/state': 'IDLE' },
};

test('only a ready or idle, authorized printer with a matching offer shows the action', () => {
  assert.equal(available(printer, update), true);
  assert.equal(available({ ...printer, state: { '/state': 'READY' } }, update), true);
  assert.equal(available(printer, undefined), false);
  assert.equal(available(undefined, update), false);
  for (const overrides of [
    { connected: false },
    { retired: true },
    { profile_matched: false },
    { model: 'COREONE_INDX' },
    { firmware: '9.2.0+17496' },
    { dialog: {} },
    { actions: ['operate'] },
    { verbs: [] },
    { state: {} },
    { state: { '/state': 'PRINTING' } },
    { state: { '/state': 'PAUSED' } },
  ])
    assert.equal(
      available({ ...printer, ...overrides }, update),
      false,
      JSON.stringify(overrides),
    );
});
