import { defineModule } from '@prusa/connect-ui/slots';
import MinimalFirmwareUpdates from './minimal-firmware-updates.js';
import { setup } from './updates.js';

export default defineModule((host) => {
  setup(host);
  host.register.deviceHeader('firmware', MinimalFirmwareUpdates);
  host.register.deviceCard('firmware', MinimalFirmwareUpdates);
});
