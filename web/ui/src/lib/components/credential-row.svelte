<script>
  import * as DropdownMenu from '$lib/components/ui/dropdown-menu/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Switch } from '$lib/components/ui/switch/index.js';
  import { Progress } from '$lib/components/ui/progress/index.js';
  import Status from '$lib/components/status.svelte';
  import AllowanceField from '$lib/components/allowance-field.svelte';
  import EllipsisIcon from '@lucide/svelte/icons/ellipsis';
  import GripIcon from '@lucide/svelte/icons/grip-vertical';
  import ChevronRightIcon from '@lucide/svelte/icons/chevron-right';
  import { bytes, dateTime, since } from '$lib/format.js';
  import { WEEKDAYS, parseDays, share, unlimited } from '$lib/allowance.js';

  /**
   * One account in the login rotation.
   *
   * Everything an operator asks about a credential is on the face of the row:
   * where it sits in the order, what it is doing right now, why it is not being
   * used if it is not, and what it has cost. The menu holds only the two
   * actions that are neither reversible nor frequent.
   */
  let {
    credential,
    condition,
    rank,
    dragging = false,
    expanded = false,
    events = [],
    reorderable = true,
    defaultAllowance = 0,
    window = null,
    onToggle,
    onPrefer,
    onArchive,
    onChangePassword,
    onSetLimits,
    onExpand,
    onNudge,
    onDragStart,
    onDragEnter,
    onDragEnd,
  } = $props();

  // A row is only draggable while the pointer is on its grip. Marking the
  // whole row draggable permanently would make selecting the username, or
  // dragging the page on a touch screen, start a reorder instead.
  let grabbed = $state(false);

  /**
   * The switch position while a change is in flight.
   *
   * The switch flips itself the moment it is pressed, but disabling the
   * account holding the session opens a confirmation first — and declining it
   * left the switch showing "off" for an account that was still very much on.
   * Holding the intended position here and dropping it when the change does
   * not happen is what makes the control tell the truth again. The value has
   * to round-trip through this variable for the correction to reach the
   * switch at all: an unchanged prop is not re-applied.
   */
  let pending = $state(null);
  const enabled = $derived(pending ?? Boolean(credential.enabled));

  $effect(() => {
    if (pending !== null && pending === Boolean(credential.enabled)) pending = null;
  });

  async function requestToggle(next) {
    pending = next;
    const applied = await onToggle?.(next);
    if (!applied) pending = null;
  }

  const usage = $derived((credential.today_rx ?? 0) + (credential.today_tx ?? 0));
  const lifetime = $derived((credential.lifetime_rx ?? 0) + (credential.lifetime_tx ?? 0));

  // A negative limit means the account is signed out for its low-usage hours,
  // which is not a cap and must not be drawn as one — a bar against a limit
  // that does not exist would read as "nearly out of data".
  const blackout = $derived(credential.low_usage === 'blackout');
  const capped = $derived(!blackout && !unlimited(credential.limit_bytes));
  const spentShare = $derived(share(usage, credential.limit_bytes));

  // The low-usage days as the selector holds them, re-read whenever the stored
  // value changes rather than copied once, so a change made in another tab is
  // not silently overwritten by whatever this row was showing. `synced` starts
  // null so the first run seeds the selector.
  const storedDays = $derived(credential.low_usage_days ?? '');
  let days = $state([]);
  let syncedDays = $state(null);
  $effect(() => {
    if (syncedDays !== storedDays) {
      syncedDays = storedDays;
      days = parseDays(storedDays);
    }
  });

  function toggleDay(value) {
    const next = days.includes(value) ? days.filter((d) => d !== value) : [...days, value];
    days = next;
    onSetLimits?.(credential.daily_limit ?? null, next);
  }

  // The portal's own sentence is worth showing only when it says more than the
  // state line already does — otherwise it is the same fact twice, in worse
  // English.
  const portalSaid = $derived(
    credential.last_error && condition.tone !== 'active' && condition.tone !== 'off'
      ? credential.last_error
      : '',
  );
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<li
  class="hover:bg-etch-soft/40 grid grid-cols-[auto_auto_minmax(0,1fr)_auto_auto_auto] items-center gap-x-3 gap-y-1 px-2 py-2.5 transition-colors sm:px-3"
  class:opacity-40={dragging}
  class:bg-etch-soft={dragging}
  data-active={condition.tone === 'active' ? '' : undefined}
  draggable={reorderable && grabbed}
  ondragstart={(event) => {
    // Firefox refuses to start a drag without payload, and the payload has to
    // be inert: the row is identified by the parent's own state, not by
    // anything a drop from another window could forge.
    event.dataTransfer?.setData('text/plain', '');
    if (event.dataTransfer) event.dataTransfer.effectAllowed = 'move';
    onDragStart?.();
  }}
  ondragover={(event) => {
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = 'move';
  }}
  ondragenter={() => onDragEnter?.()}
  ondrop={(event) => {
    event.preventDefault();
    grabbed = false;
    onDragEnd?.();
  }}
  ondragend={() => {
    grabbed = false;
    onDragEnd?.();
  }}
>
  <!-- The grip is the drag handle and the keyboard reorder control at once, so
       the two paths cannot drift apart. Dragging is armed only while the
       pointer is on it: a permanently draggable row would hijack selecting the
       username, and scrolling the list on a touch screen. -->
  <button
    type="button"
    class="text-ink-faint hover:text-ink-dim -m-1 cursor-grab touch-none p-1 active:cursor-grabbing disabled:cursor-default disabled:opacity-30"
    disabled={!reorderable}
    aria-label={`Reorder ${credential.username}. Use the arrow keys.`}
    title="Drag to reorder, or use the arrow keys"
    onpointerdown={() => (grabbed = true)}
    onpointerup={() => (grabbed = false)}
    onkeydown={(event) => {
      if (event.key === 'ArrowUp' || event.key === 'ArrowDown') {
        event.preventDefault();
        onNudge?.(event.key === 'ArrowUp' ? -1 : 1);
      }
    }}
  >
    <GripIcon class="size-3.5" />
  </button>

  <span class="readout text-ink-faint w-5 flex-none text-right text-[11px]">{rank}</span>

  <div class="min-w-0">
    <div class="flex min-w-0 items-center gap-2">
      <Status status={condition.status} />
      <button
        type="button"
        class="min-w-0 truncate text-left text-[13px] font-medium"
        class:text-good={condition.tone === 'active'}
        onclick={onExpand}
        aria-expanded={expanded}
      >
        {credential.username}
      </button>
      <ChevronRightIcon
        class="text-ink-faint size-3 flex-none transition-transform {expanded ? 'rotate-90' : ''}"
      />
    </div>

    <div class="text-ink-faint mt-0.5 flex min-w-0 flex-wrap items-center gap-x-1.5 text-[11.5px]">
      <span class:text-ink-dim={condition.tone === 'active'}>{condition.headline}</span>
      {#if condition.detail}
        <span aria-hidden="true">·</span>
        <span class="readout">{condition.detail}</span>
      {/if}
    </div>

    {#if portalSaid}
      <p class="text-ink-faint mt-0.5 truncate text-[11px] italic" title={portalSaid}>
        “{portalSaid}”
      </p>
    {/if}
  </div>

  <!-- An account that has moved nothing today and has no cap shows nothing
       rather than a dash under a label: on a phone that pair costs more width
       than it is worth. Once there is an allowance the figure is only half the
       answer — "1.2 GB" means nothing without the number it is counting
       towards — so the cap and a bar come with it. -->
  <div class="w-20 text-right sm:w-24">
    {#if usage || capped}
      <div class="readout text-ink-dim text-[12px]">
        {bytes(usage)}{#if capped}<span class="text-ink-faint"> / {bytes(credential.limit_bytes)}</span>{/if}
      </div>
      {#if capped}
        <Progress value={spentShare} class="mt-1 h-1" />
      {:else}
        <div class="silk hidden sm:block">today</div>
      {/if}
    {/if}
  </div>

  <Switch
    size="sm"
    checked={enabled}
    onCheckedChange={requestToggle}
    aria-label={`${enabled ? 'Disable' : 'Enable'} ${credential.username}`}
  />

  <DropdownMenu.Root>
    <DropdownMenu.Trigger>
      {#snippet child({ props })}
        <Button
          {...props}
          variant="ghost"
          size="icon"
          class="size-7"
          aria-label={`More actions for ${credential.username}`}
        >
          <EllipsisIcon class="size-3.5" />
        </Button>
      {/snippet}
    </DropdownMenu.Trigger>
    <DropdownMenu.Content align="end">
      <DropdownMenu.Item disabled={!credential.enabled} onSelect={() => onPrefer?.()}>
        Try this one first
      </DropdownMenu.Item>
      <DropdownMenu.Item onSelect={() => onChangePassword?.()}>Change password</DropdownMenu.Item>
      <DropdownMenu.Separator />
      <DropdownMenu.Item
        variant="destructive"
        disabled={condition.tone === 'active'}
        onSelect={() => onArchive?.()}
      >
        Archive
      </DropdownMenu.Item>
    </DropdownMenu.Content>
  </DropdownMenu.Root>

  {#if expanded}
    <div class="col-span-full pt-2 pl-9">
      <div class="border-l pl-3">
        {#if condition.hint}
          <p class="text-ink-dim mb-2 max-w-prose text-[11.5px]">{condition.hint}</p>
        {/if}

        <dl class="text-[11px]">
          <div class="flex gap-2">
            <dt class="silk w-24 flex-none pt-0.5">last worked</dt>
            <dd class="readout text-ink-dim">{dateTime(credential.last_success_at)}</dd>
          </div>
          <div class="flex gap-2">
            <dt class="silk w-24 flex-none pt-0.5">last tried</dt>
            <dd class="readout text-ink-dim">{dateTime(credential.last_attempt_at)}</dd>
          </div>
          <div class="flex gap-2">
            <dt class="silk w-24 flex-none pt-0.5">total moved</dt>
            <dd class="readout text-ink-dim">{bytes(lifetime)}</dd>
          </div>
          <div class="flex gap-2">
            <dt class="silk w-24 flex-none pt-0.5">added</dt>
            <dd class="readout text-ink-dim">{dateTime(credential.created_at)}</dd>
          </div>
        </dl>

        <div class="mt-3 max-w-sm space-y-3 border-t pt-3">
          <AllowanceField
            id={`allowance-${credential.id}`}
            limit={credential.daily_limit ?? null}
            inherited={defaultAllowance}
            label="Daily allowance"
            description="What the router will spend on this account in a day."
            onSave={(limit) => onSetLimits?.(limit, days)}
          />

          <div class="space-y-1.5">
            <p class="text-[11px] font-medium">Low-usage days</p>
            <div class="flex gap-1">
              {#each WEEKDAYS as weekday (weekday.value)}
                {@const on = days.includes(weekday.value)}
                <button
                  type="button"
                  class="size-7 rounded-md border text-[11px] transition-colors {on
                    ? 'bg-primary text-primary-foreground border-primary'
                    : 'text-ink-faint hover:bg-etch-soft'}"
                  aria-pressed={on}
                  aria-label={`${weekday.name}${on ? ' is' : ' is not'} a low-usage day`}
                  title={weekday.name}
                  onclick={() => toggleDay(weekday.value)}
                >
                  {weekday.label}
                </button>
              {/each}
            </div>
            <p class="text-ink-faint max-w-prose text-[11px]">
              Days its owner needs it themselves. On these days the router
              {#if window}
                signs out of this account between <span class="readout">{window.start}</span> and
                <span class="readout">{window.end}</span> and will not log in with it at all;
              {:else}
                signs out of this account for the low-usage hours and will not log in with it;
              {/if}
              before that it keeps to a small allowance and tries every other account first, and
              afterwards the ordinary allowance applies to the rest of the day.
            </p>
          </div>
        </div>

        {#if events.length > 0}
          <ul class="mt-3 space-y-0.5 border-t pt-3">
            {#each events as event (event.id)}
              <li class="text-ink-faint flex gap-2 text-[11px]">
                <span class="readout w-24 flex-none">{since(event.created_at)}</span>
                <span class="min-w-0 truncate" title={event.message}>{event.message}</span>
              </li>
            {/each}
          </ul>
        {/if}
      </div>
    </div>
  {/if}
</li>
