// PCL only includes irreversible verbs for the owner or a person granted
// that specific verb. The configure role alone is insufficient.
export function available(device, update) {
  return Boolean(
    update &&
    device?.connected &&
    !device.retired &&
    !device.dialog &&
    device.profile_matched &&
    device.firmware === update.installed &&
    device.model === update.model &&
    ['IDLE', 'READY'].includes(device.state?.['/state']) &&
    device.actions?.includes('operate') &&
    device.actions?.includes('configure') &&
    device.verbs?.includes('core.command.flash'),
  );
}
