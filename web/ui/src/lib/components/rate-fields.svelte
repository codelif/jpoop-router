<script>
  import { Input } from '$lib/components/ui/input/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Label } from '$lib/components/ui/label/index.js';

  const BITS_PER_MBIT = 1e6;
  const MIN_CAP_BPS = 64_000;

  let { id = 'device-rate', key = '', down = null, up = null, onSave } = $props();

  let draftDown = $state('');
  let draftUp = $state('');
  let busy = $state(false);
  let invalid = $state('');

  function toField(bps) {
    if (bps === null || bps === undefined || Number(bps) <= 0) return '';
    return String(Number((Number(bps) / BITS_PER_MBIT).toFixed(3)));
  }

  function fromField(text) {
    const raw = String(text ?? '').trim();
    if (raw === '') return { ok: true, bps: null };
    const mbit = Number(raw);
    if (!Number.isFinite(mbit) || mbit < 0) {
      return { ok: false, error: 'Enter Mbit/s as a number, or leave empty for no cap.' };
    }
    if (mbit === 0) return { ok: true, bps: null };
    const bps = Math.round(mbit * BITS_PER_MBIT);
    if (bps < MIN_CAP_BPS) {
      return { ok: false, error: 'Minimum speed cap is 0.064 Mbit/s (64 kbit/s).' };
    }
    return { ok: true, bps };
  }

  const storedDown = $derived(toField(down));
  const storedUp = $derived(toField(up));

  // resync drafts when switching devices or after a save lands
  let synced = $state(null);
  $effect(() => {
    const marker = `${key}|${storedDown}|${storedUp}`;
    if (synced !== marker) {
      synced = marker;
      draftDown = storedDown;
      draftUp = storedUp;
      invalid = '';
    }
  });

  const dirty = $derived(draftDown.trim() !== storedDown || draftUp.trim() !== storedUp);

  async function save() {
    const parsedDown = fromField(draftDown);
    if (!parsedDown.ok) {
      invalid = parsedDown.error;
      return;
    }
    const parsedUp = fromField(draftUp);
    if (!parsedUp.ok) {
      invalid = parsedUp.error;
      return;
    }
    invalid = '';

    busy = true;
    try {
      await onSave?.(parsedDown.bps, parsedUp.bps);
    } finally {
      busy = false;
    }
  }
</script>

<div class="space-y-2">
  <div class="grid grid-cols-2 gap-2">
    <div class="space-y-1">
      <Label for={`${id}-down`}>Download cap</Label>
      <div class="relative">
        <Input
          id={`${id}-down`}
          bind:value={draftDown}
          inputmode="decimal"
          placeholder="No cap"
          aria-invalid={Boolean(invalid) || undefined}
          class="pr-14"
          onkeydown={(event) => event.key === 'Enter' && save()}
          oninput={() => (invalid = '')}
        />
        <span class="text-ink-faint pointer-events-none absolute inset-y-0 right-3 flex items-center text-xs">
          Mbit/s
        </span>
      </div>
    </div>

    <div class="space-y-1">
      <Label for={`${id}-up`}>Upload cap</Label>
      <div class="relative">
        <Input
          id={`${id}-up`}
          bind:value={draftUp}
          inputmode="decimal"
          placeholder="No cap"
          aria-invalid={Boolean(invalid) || undefined}
          class="pr-14"
          onkeydown={(event) => event.key === 'Enter' && save()}
          oninput={() => (invalid = '')}
        />
        <span class="text-ink-faint pointer-events-none absolute inset-y-0 right-3 flex items-center text-xs">
          Mbit/s
        </span>
      </div>
    </div>
  </div>

  <div class="flex items-center justify-between gap-3">
    {#if invalid}
      <p class="text-critical text-xs">{invalid}</p>
    {:else}
      <p class="text-muted-foreground text-xs">
        Caps this device's bandwidth. Leave empty for no cap.
      </p>
    {/if}
    <Button onclick={save} disabled={busy || !dirty}>Save</Button>
  </div>
</div>
