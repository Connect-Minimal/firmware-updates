<script>
  import { Button, ConfirmDialog, Progress, Spinner } from '@prusa/connect-ui/primitives';
  import { currentSession } from './updates.js';
  import { available } from './visibility.js';

  let { deviceId } = $props();
  const { host, updates, upgrade } = currentSession();
  const { t } = host;
  const printer = $derived(host.fleet.device(deviceId));
  const offer = $derived(updates.offers[deviceId]);
  const pending = $derived(updates.running[deviceId]);
  const failure = $derived(updates.errors[deviceId]);
  const installed = $derived(printer?.firmware ?? '');
  const version = $derived(installed.split('+')[0]);
  let selection = $state();

  function ask() {
    selection = { id: deviceId, offer, name: printer.name || printer.serial };
  }

  function confirm() {
    if (selection) void upgrade(selection.id, selection.offer);
    selection = undefined;
  }
</script>

{#if available(printer, offer) || pending || failure}
  <div class="placement">
    <div class="firmware flex items-center gap-1 text-xs font-normal">
      <span class="flex shrink-0 items-center gap-1 text-muted-foreground">
        <svg
          aria-hidden="true"
          width="14"
          height="14"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="2"
          stroke-linecap="round"
          stroke-linejoin="round"
        >
          <path d="M13.5 2 3 14h7.5L10 22l11-13h-8z" />
        </svg>
        {t('firmware.label')}
        {#if pending && !failure}
          <span role="status">{t('firmware.' + pending.phase)}</span>
        {/if}
      </span>
      {#if pending && !failure}
        {#if pending.phase === 'installing' || pending.phase === 'waiting'}
          <span class="activity">
            <Spinner size="sm" tone="primary" />
          </span>
        {:else}
          <div class="meter">
            <Progress value={pending.percent ?? null} size="sm" aria-label={t('firmware.' + pending.phase)} />
          </div>
        {/if}
      {:else}
        <span class="version font-mono text-foreground" title={installed}
          >{version}<span class="build">{installed.slice(version.length)}</span></span
        >
        {#if failure}
          <span class="failure text-destructive-text" role="alert"
            >{t('firmware.' + failure)}</span
          >
        {:else}
          <Button variant="link" class="firmware-action" onclick={ask}>
            <svg
              class="size-firmware"
              aria-hidden="true"
              width="14"
              height="14"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <path
                d="M12 2v12m-5-5 5 5 5-5M5 13l-2 4v3a1 1 0 0 0 1 1h16a1 1 0 0 0 1-1v-3l-2-4M3 17h18m-4 2h1"
              />
            </svg>
            {t('firmware.action', { version: offer.target })}
          </Button>
        {/if}
      {/if}
    </div>
  </div>

  {#if selection}
    <ConfirmDialog
      open
      variant="confirm"
      title={t('firmware.title', {
        printer: selection.name,
        version: selection.offer.target,
      })}
      description={t('firmware.description', { installed: selection.offer.installed })}
      confirmLabel={t('firmware.confirm')}
      confirmDisabled={deviceId !== selection.id || !available(printer, selection.offer)}
      onOpenChange={(open) => {
        if (!open) selection = undefined;
      }}
      onConfirm={confirm}
    />
  {/if}
{/if}

<style>
  /* PCL beta.4 reserves a line even for an empty device_card. Collapse
     the enclosing flex item only when ours is its sole contribution. */
  :global(
    [data-slot='device-card'][data-module='com.nebhale.connect-minimal.firmware-updates']:empty
  ),
  :global(
    [data-slot='printer-card']
      div:has(
        > [data-slot='device-card'][data-module='com.nebhale.connect-minimal.firmware-updates']:only-child:empty
      )
  ) {
    display: none;
  }

  /* DetailHeader switches from stacked to a size-32 illustration plus
     gap-4 at 40rem. Match the filament control's px-1.5 inset. */
  :global([data-slot='device-header']) .placement {
    container: firmware-header / inline-size;
    margin-block-start: calc(-3 * var(--spacing));
  }
  @container firmware-header (min-width: 40rem) {
    .firmware {
      margin-inline-start: calc(36 * var(--spacing));
    }
  }
  :global([data-slot='device-header']) .firmware {
    padding-inline-start: calc(1.5 * var(--spacing));
  }
  :global([data-slot='device-card']) .placement {
    height: 100%;
    container: firmware-card / inline-size;
  }
  @container firmware-card (max-width: 18rem) {
    .build {
      display: none;
    }
  }
  @container firmware-card (max-width: 14.5rem) {
    .firmware {
      font-size: 0.6875rem;
      gap: 0.125rem;
    }
  }
  .firmware {
    white-space: nowrap;
    min-width: 0;
  }
  .meter {
    min-width: 1.5rem;
    flex: 1 1 9rem;
    margin-inline-start: 0.25rem;
  }
  .activity {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex: none;
    margin-inline-start: 0.25rem;
    width: 14px;
    height: 14px;
  }
  .activity :global(svg) {
    max-width: 100%;
    max-height: 100%;
  }
  :global([data-slot='device-header']) .meter {
    max-width: 8rem;
  }
  @container firmware-card (max-width: 16rem) {
    .meter { margin-inline-start: 0.125rem; }
  }
  .failure {
    margin-inline-start: 0.25rem;
    flex-shrink: 0;
  }
  .version {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .firmware :global(.firmware-action) {
    position: relative;
    z-index: 1;
    display: inline-flex;
    align-items: center;
    gap: 0.25rem;
    white-space: nowrap;
    margin-inline-start: 0.25rem;
  }
  .firmware :global(.firmware-action:focus-visible) {
    outline: 2px solid var(--ring);
    outline-offset: -2px;
  }
  :global([data-slot='device-card']) .firmware {
    height: 100%;
  }
  :global([data-slot='device-card']) .firmware :global(.firmware-action),
  :global([data-slot='device-card']) .failure {
    margin-inline-start: auto;
  }
</style>
