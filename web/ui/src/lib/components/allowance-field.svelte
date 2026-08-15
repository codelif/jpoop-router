<script>
  import { Input } from '$lib/components/ui/input/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import { toField, fromField } from '$lib/allowance.js';
  import { bytes } from '$lib/format.js';

  /**
   * The daily allowance editor, shared by accounts and devices.
   *
   * One field for three states. Leaving it empty inherits the site default,
   * which is what nearly every row wants; a number overrides it; and 0 means
   * never cap this one. The placeholder shows the inherited figure rather than
   * a hint, so an empty field still answers "how much does this one get".
   */
  let {
    id,
    limit = null,
    inherited = 0,
    label = 'Daily allowance',
    description = '',
    onSave,
  } = $props();

  let draft = $state('');
  let busy = $state(false);
  let invalid = $state(false);

  // The field follows the stored value whenever that changes underneath —
  // another tab, or the save that just landed — but not on every render, which
  // would fight the operator for the cursor while they type. `synced` starts
  // null so the first run of the effect seeds the field; taking the initial
  // value from the prop directly would capture it once and never update.
  const stored = $derived(toField(limit));
  let synced = $state(null);
  $effect(() => {
    if (synced !== stored) {
      synced = stored;
      draft = stored;
    }
  });

  const dirty = $derived(draft.trim() !== stored);

  async function save() {
    const parsed = fromField(draft);
    invalid = !parsed.ok;
    if (!parsed.ok) return;

    busy = true;
    try {
      await onSave?.(parsed.limit);
    } finally {
      busy = false;
    }
  }
</script>

<div class="space-y-2">
  <Label for={id}>{label}</Label>
  <div class="flex gap-2">
    <div class="relative flex-1">
      <Input
        {id}
        bind:value={draft}
        inputmode="decimal"
        placeholder={inherited > 0 ? toField(inherited) : '0'}
        aria-invalid={invalid || undefined}
        class="pr-9"
        onkeydown={(event) => event.key === 'Enter' && save()}
        oninput={() => (invalid = false)}
      />
      <span class="text-ink-faint pointer-events-none absolute inset-y-0 right-3 flex items-center text-xs">
        GB
      </span>
    </div>
    <Button onclick={save} disabled={busy || !dirty}>Save</Button>
  </div>

  {#if invalid}
    <p class="text-critical text-xs">
      That is not a number of gigabytes. Leave it empty to use the site default.
    </p>
  {:else}
    <p class="text-muted-foreground text-xs">
      {description}
      Empty uses the site default of {bytes(inherited)}; 0 means never capped.
    </p>
  {/if}
</div>
