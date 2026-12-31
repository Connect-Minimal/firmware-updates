export const continuityLost = 'com.prusa.connect.stream.continuity.lost';

export const deviceEvents = [
  'com.prusa.connect.device.arrived',
  'com.prusa.connect.device.departed',
  'com.prusa.connect.device.presence.changed',
  'com.prusa.connect.device.link.changed',
  'com.prusa.connect.device.record.changed',
  continuityLost,
];

// Keep reads serial so each successful response can be applied in order.
// Events during a read queue one follow-up, even on a continuously busy stream.
// Retry failed reads with backoff, without clearing progress or waiting for
// another change to an otherwise idle printer.
export function reader(signal, read, apply) {
  let loading = false;
  let pending = false;
  let retry;
  let delay = 1000;
  signal.addEventListener('abort', () => clearTimeout(retry), { once: true });
  return async function refresh() {
    if (signal.aborted) return;
    if (loading) {
      pending = true;
      return;
    }
    clearTimeout(retry);
    loading = true;
    try {
      do {
        pending = false;
        const value = await read();
        delay = 1000;
        if (!signal.aborted) apply(value);
      } while (pending && !signal.aborted);
    } catch {
      if (!signal.aborted) {
        retry = setTimeout(refresh, delay);
        delay = Math.min(30_000, delay * 2);
      }
    } finally {
      loading = false;
    }
  };
}

// The SDK handles reconnections. If the iterator itself ends, reattach and
// read again rather than leaving the UI with no event source.
export function watch({ client, signal }, types, refresh, handle = refresh) {
  let retry;
  async function listen() {
    if (signal.aborted) return;
    try {
      const events = client.events({ types, signal });
      void refresh();
      for await (const event of events) {
        if (types.includes(event.type)) handle(event);
      }
    } catch (error) {
      if (!signal.aborted) console.warn('Firmware event stream ended', error);
    }
    if (!signal.aborted) retry = setTimeout(listen, 2000);
  }
  signal.addEventListener('abort', () => clearTimeout(retry), { once: true });
  void listen();
}

export function followOffers(host, apply) {
  const { client, namespace, signal } = host;
  const list = {
    id: 'listMinimalFirmwareUpdates',
    method: 'GET',
    path: '/api/v1/modules/' + namespace + '/updates',
    response: 'json',
    anonymous: false,
  };
  const refresh = reader(signal, () => client.transport.call(list, {}, signal), apply);
  watch(host, [namespace + '.releases.changed', ...deviceEvents], refresh);
  return refresh;
}
