import { continuityLost, deviceEvents, reader, watch } from './live.js';

const moved = 'com.prusa.connect.device.transfer.progressed';
const settled = 'com.prusa.connect.device.transfer.settled';
const phases = {
  ready: 'downloading',
  starting: 'downloading',
  checking: 'uploading',
};

// This controller is shared by every card and header in the session. The
// server owns the attempt, including the confirmed selection and USB path.
export function followUpgrades(host, updates, refreshOffers) {
  const { client, namespace, signal } = host;
  const base = '/api/v1/modules/' + namespace;
  const pending = new Set();
  const sent = new Map();
  const histories = new Map();
  const status = {
    id: 'getFirmwareProgress',
    method: 'GET',
    path: base + '/progress',
    response: 'json',
    anonymous: false,
  };
  const refresh = reader(signal, () => client.transport.call(status, {}, signal), apply);

  // Restore each upload independently. A failed read retries only this
  // printer and never counts as a successful listing with no active copy.
  function restoreTransfer(id, job) {
    const controller = new AbortController();
    histories.set(id, controller);
    const active = AbortSignal.any([signal, controller.signal]);
    const lookup = reader(
      active,
      () => client.listDeviceTransfers({ path: { device_id: id } }, active),
      (list) => transfer(id, list.items?.find((item) => item.transfer_id === job.transfer)),
    );
    void lookup();
  }

  // A new stream may have missed settlement. Read current attempts first
  // and restore history only for transfers that are still outstanding.
  function resync() {
    for (const controller of histories.values()) controller.abort();
    histories.clear();
    return refresh();
  }

  function post(id, step, body) {
    const route = {
      id: step ? 'continueFirmwareUpgrade' : 'upgradeFirmware',
      method: 'POST',
      path: base + '/upgrade/{id}' + (step ? '/{step}' : ''),
      body: 'application/json',
      response: 'json',
      anonymous: false,
    };
    return client.transport.call(route, { path: step ? { id, step } : { id }, body }, signal);
  }

  function rejected(id, reason) {
    delete updates.running[id];
    updates.errors[id] = reason;
    setTimeout(() => {
      if (!signal.aborted && !updates.running[id] && updates.errors[id] === reason) delete updates.errors[id];
    }, 30_000);
  }

  async function upgrade(id, selection) {
    if (pending.has(id) || updates.running[id]) return;
    pending.add(id);
    delete updates.errors[id];
    updates.running[id] = { phase: 'downloading' };
    try {
      await post(id, null, selection);
    } catch (error) {
      const code = error.body?.code;
      rejected(id, ['busy', 'unavailable', 'changed', 'usb'].includes(code) ? code : 'unknown');
    } finally {
      pending.delete(id);
      void refresh();
    }
  }

  async function advance(id, job, step) {
    if (signal.aborted || sent.has(id)) return;
    const request = { attempt: job.attempt, phase: job.phase, interrupted: false };
    sent.set(id, request);
    try {
      await post(id, step, { attempt: job.attempt });
    } catch {
      // The server or another tab may have advanced already. Only prompt
      // for a reload if a fresh read still calls for this exact step.
      request.interrupted = true;
    } finally {
      void refresh();
    }
  }

  function transfer(id, record) {
    const row = updates.running[id];
    if (!row || row.phase !== 'uploading' || !row.transfer) return;
    if (record?.bytes_total > 0 && Number.isFinite(record.bytes_sent)) {
      const percent = Math.floor((100 * record.bytes_sent) / record.bytes_total);
      row.percent = Math.max(row.percent, Math.min(100, percent));
    }
    // PCL without a history adapter only lists running transfers. The server
    // checks the durable PCL receipt even if the listing no longer has a row.
    if (!record || (record.state && !['queued', 'sending'].includes(record.state))) {
      void advance(id, row, 'install');
    }
  }

  function apply(jobs) {
    for (const [id, request] of sent) {
      const job = jobs[id];
      if (!job || job.attempt !== request.attempt || job.phase !== request.phase) sent.delete(id);
    }
    for (const [id, row] of Object.entries(updates.running)) {
      const job = jobs[id];
      if (job?.phase !== 'uploading' || job.attempt !== row.attempt || job.transfer !== row.transfer) {
        histories.get(id)?.abort();
        histories.delete(id);
      }
      if (job || pending.has(id)) continue;
      if (row.phase === 'installing' || row.phase === 'waiting') delete updates.offers[id];
      delete updates.running[id];
      delete updates.errors[id];
      void refreshOffers();
    }
    for (const [id, job] of Object.entries(jobs)) {
      if (job.failure) {
        // The server owns this failure's lifetime, including across reloads.
        updates.running[id] = { phase: 'failed' };
        updates.errors[id] = job.failure;
        continue;
      }
      const previous = updates.running[id];
      if (sent.get(id)?.interrupted) updates.errors[id] = 'resume';
      else delete updates.errors[id];
      const phase = phases[job.phase] ?? job.phase;
      const percent = job.phase === 'checking' ? 100 : (job.percent ?? 0);
      updates.running[id] = {
        attempt: job.attempt,
        phase,
        transfer: job.phase === 'uploading' ? job.transfer : undefined,
        percent: job.transfer && previous?.transfer === job.transfer
          ? Math.max(previous.percent, percent) : percent,
      };
      if (job.phase === 'ready') void advance(id, job, 'copy');
      if (job.phase === 'uploading' && !histories.has(id)) restoreTransfer(id, job);
    }
  }

  const types = [namespace + '.upgrade.changed', moved, settled, ...deviceEvents];
  watch(host, types, resync, (event) => {
    if (event.type === continuityLost) return void resync();
    if (event.type !== moved && event.type !== settled) return void refresh();
    const id = event.payload?.transfer_id;
    if (!id) return;
    for (const [printer, row] of Object.entries(updates.running)) {
      if (row.transfer === id) return transfer(printer, event.payload);
    }
  });
  return upgrade;
}
