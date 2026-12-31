import { followOffers } from './live.js';
import { followUpgrades } from './progress.js';

let session;
export const currentSession = () => session;

export function setup(host) {
  const updates = $state({ offers: {}, running: {}, errors: {} });
  const refresh = followOffers(host, (offers) => {
    updates.offers = offers;
  });
  const upgrade = followUpgrades(host, updates, refresh);
  session = { host, updates, upgrade };
}
