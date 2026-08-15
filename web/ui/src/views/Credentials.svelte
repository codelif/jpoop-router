<script>
  import { toast } from 'svelte-sonner';
  import * as AlertDialog from '$lib/components/ui/alert-dialog/index.js';
  import * as Dialog from '$lib/components/ui/dialog/index.js';
  import * as Tabs from '$lib/components/ui/tabs/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import { Textarea } from '$lib/components/ui/textarea/index.js';
  import Panel from '$lib/components/panel.svelte';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import CredentialRow from '$lib/components/credential-row.svelte';
  import PlusIcon from '@lucide/svelte/icons/plus';
  import SearchIcon from '@lucide/svelte/icons/search';
  import RotateIcon from '@lucide/svelte/icons/rotate-cw';
  import ChevronRightIcon from '@lucide/svelte/icons/chevron-right';
  import { api, ApiError } from '$lib/api.js';
  import { bytes, duration } from '$lib/format.js';
  import { credentialState, nextCredential, parseAccountList } from '$lib/credentials.js';
  import { windowHours } from '$lib/allowance.js';

  let { snapshot, act } = $props();

  // A clock the page owns, so cooldown countdowns tick between stream frames
  // — those arrive every ten seconds at best, and a countdown that jumps in
  // ten-second steps reads as broken rather than as precise.
  let now = $state(Date.now() / 1000);
  $effect(() => {
    const timer = setInterval(() => (now = Date.now() / 1000), 1000);
    return () => clearInterval(timer);
  });

  let adding = $state(false);
  let newUsername = $state('');
  let newPassword = $state('');
  let pasted = $state('');
  let bulkReport = $state('');
  let busy = $state(false);

  let editing = $state(null);
  let newSecret = $state('');

  let confirmArchive = $state(null);
  let confirmRelease = $state(null);

  let query = $state('');
  let expandedId = $state(0);
  let announcement = $state('');
  let hintDismissed = $state(false);

  let archivedOpen = $state(false);
  let archived = $state([]);

  // The order the operator is dragging, held apart from the snapshot so the
  // list does not jump back under the pointer between frames.
  let localOrder = $state(null);
  let draggingId = $state(0);

  const runtime = $derived(snapshot.runtime ?? {});
  const activeId = $derived(Number(runtime.active_credential_id ?? 0));
  const preferredId = $derived(Number(runtime.preferred_credential_id ?? 0));
  const sessionStartedAt = $derived(Number(runtime.session_started_at ?? 0));
  const captiveOnline = $derived(Boolean(snapshot.health?.captive_online));

  const stored = $derived(snapshot.credentials ?? []);
  const credentials = $derived.by(() => {
    if (!localOrder) return stored;
    const byId = new Map(stored.map((c) => [c.id, c]));
    const dragged = localOrder.map((id) => byId.get(id)).filter(Boolean);
    // A credential added or archived in another tab while this one was mid-drag
    // is not in the local order; fall back rather than hide it.
    return dragged.length === stored.length ? dragged : stored;
  });

  const active = $derived(credentials.find((c) => c.id === activeId) ?? null);
  const next = $derived(nextCredential(credentials, { activeId, preferredId }, now));

  const window = $derived(windowHours(snapshot.router?.limits));

  const states = $derived(
    new Map(
      credentials.map((c) => [
        c.id,
        credentialState(c, { activeId, nextId: next?.id ?? 0, window }, now),
      ]),
    ),
  );

  const counts = $derived.by(() => {
    let ready = 0;
    let cooling = 0;
    let off = 0;
    for (const credential of credentials) {
      const tone = states.get(credential.id)?.tone;
      if (tone === 'off') off += 1;
      else if (tone === 'cooling') cooling += 1;
      else if (credential.id !== activeId) ready += 1;
    }
    return { ready, cooling, off };
  });

  const visible = $derived(
    query.trim()
      ? credentials.filter((c) => c.username.toLowerCase().includes(query.trim().toLowerCase()))
      : credentials,
  );

  // Events name the credential they belong to by username — the log outlives
  // the row, so it is joined that way rather than by id.
  const eventsByUsername = $derived.by(() => {
    const grouped = new Map();
    for (const event of snapshot.events ?? []) {
      if (!event.username) continue;
      const list = grouped.get(event.username) ?? [];
      if (list.length < 5) list.push(event);
      grouped.set(event.username, list);
    }
    return grouped;
  });

  /**
   * A better order, if there is an obviously better one.
   *
   * Only a suggestion: the rotation order is the operator's, and an account
   * kept last on purpose is not a mistake. But an account that is out of data
   * sitting above three that are ready costs a wasted login attempt on every
   * cycle, and nothing on the old page made that visible.
   */
  const rank = (credential) => {
    const tone = states.get(credential.id)?.tone;
    if (tone === 'off') return 2;
    if (tone === 'cooling') return 1;
    // The account holding the session ranks with the ready ones rather than
    // above them: it is already in use, so hoisting it would suggest a change
    // that buys nothing and would make the hint permanent.
    return 0;
  };

  const tidyOrder = $derived(
    [...credentials]
      .map((credential, index) => ({ credential, index }))
      .sort((a, b) => rank(a.credential) - rank(b.credential) || a.index - b.index)
      .map((entry) => entry.credential.id),
  );

  const untidy = $derived(
    !hintDismissed &&
      credentials.length > 2 &&
      tidyOrder.some((id, index) => credentials[index]?.id !== id),
  );

  // Hold the dragged order until the router's own copy agrees with it.
  // Dropping it the moment the request returns would let one stale stream
  // frame put the list back where it was, a frame before the new order
  // arrives — a visible snap backwards for something that in fact succeeded.
  $effect(() => {
    if (localOrder && localOrder.every((id, index) => stored[index]?.id === id)) {
      localOrder = null;
    }
  });

  async function commitOrder(ids) {
    localOrder = ids;
    const saved = await act(() => api.reorderCredentials(ids), 'Order saved');
    // A rejected reorder has to snap back, or the page quietly disagrees with
    // the router about which account is tried first.
    if (saved === null) localOrder = null;
    return saved;
  }

  function move(id, delta) {
    const ids = credentials.map((c) => c.id);
    const from = ids.indexOf(id);
    const to = from + delta;
    if (from < 0 || to < 0 || to >= ids.length) return;
    ids.splice(to, 0, ...ids.splice(from, 1));
    const credential = credentials.find((c) => c.id === id);
    announcement = `${credential?.username} moved to position ${to + 1} of ${ids.length}`;
    commitOrder(ids);
  }

  function dragOver(id) {
    if (!draggingId || draggingId === id) return;
    const ids = (localOrder ?? credentials.map((c) => c.id)).slice();
    const from = ids.indexOf(draggingId);
    const to = ids.indexOf(id);
    if (from < 0 || to < 0) return;
    ids.splice(to, 0, ...ids.splice(from, 1));
    localOrder = ids;
  }

  function dropped() {
    if (!draggingId) return;
    draggingId = 0;
    const ids = localOrder;
    if (!ids) return;
    if (ids.every((id, index) => stored[index]?.id === id)) {
      localOrder = null;
      return;
    }
    commitOrder(ids);
  }

  /**
   * Handles a switch being flipped. Returns whether the change was applied, so
   * a row whose change was refused or deferred can put its switch back.
   */
  async function toggle(credential, enabled) {
    // Switching an account off now signs it out of the portal for real. When
    // it is the one holding the session that is an upstream action with a
    // visible consequence — the router changes accounts — so it gets a
    // confirmation rather than a silent flick of a switch.
    if (!enabled && credential.id === activeId) {
      confirmRelease = credential.id;
      return false;
    }
    const saved = await act(
      () => api.toggleCredential(credential.id, enabled),
      enabled ? `${credential.username} rejoined the rotation` : `${credential.username} disabled`,
    );
    return saved !== null;
  }

  async function releaseActive() {
    const credential = credentials.find((c) => c.id === confirmRelease);
    confirmRelease = null;
    if (!credential) return;

    const result = await act(() => api.toggleCredential(credential.id, false));
    if (result === null) return;
    // The daemon reports a sign-out the gateway would not confirm as a warning
    // rather than a failure: the router has given the session up either way,
    // and the operator should know the gateway may not agree yet.
    if (result?.warning) {
      toast.warning(result.warning);
    } else {
      toast.success(`${credential.username} is signed out of the campus portal`);
    }
  }

  async function addCredential(event) {
    event.preventDefault();
    const created = await act(
      () => api.saveCredential({ username: newUsername, password: newPassword, enabled: true }),
      'Credential added',
    );
    if (created) {
      newUsername = '';
      newPassword = '';
      adding = false;
    }
  }

  const parsed = $derived(parseAccountList(pasted));

  /**
   * Adds every account in the pasted list, reporting per line.
   *
   * Twelve accounts went into this router one two-field dialog at a time. A
   * partial failure keeps the lines that failed in the box — with their
   * passwords, which is the only copy the console will ever have — so a second
   * press retries exactly those and nothing is quietly lost.
   */
  async function addMany() {
    busy = true;
    const failures = [];
    const survivors = [];
    let added = 0;

    for (const [index, entry] of parsed.entries()) {
      try {
        await api.saveCredential({ ...entry, enabled: true });
        added += 1;
      } catch (error) {
        if (error instanceof ApiError && error.unauthenticated) {
          // The session has gone. Keep everything still unsent and hand the
          // error to act(), which is what tears the stream down and returns
          // to the sign-in screen.
          survivors.push(...parsed.slice(index).map((e) => `${e.username}:${e.password}`));
          await act(() => Promise.reject(error));
          break;
        }
        failures.push(`${entry.username}: ${error.message ?? 'could not be added'}`);
        survivors.push(`${entry.username}:${entry.password}`);
      }
    }

    busy = false;
    bulkReport = failures.join('\n');
    pasted = survivors.join('\n');
    if (added > 0) {
      toast.success(`${added} account${added === 1 ? '' : 's'} added`);
      if (survivors.length === 0) adding = false;
    }
  }

  async function updatePassword(event) {
    event.preventDefault();
    const credential = credentials.find((c) => c.id === editing);
    if (!credential) return;
    const saved = await act(
      () =>
        api.saveCredential({
          id: credential.id,
          username: credential.username,
          password: newSecret,
          enabled: Boolean(credential.enabled),
        }),
      'Password updated',
    );
    if (saved) {
      newSecret = '';
      editing = null;
    }
  }

  async function loadArchived() {
    archivedOpen = !archivedOpen;
    if (!archivedOpen) return;
    archived = (await act(() => api.archivedCredentials())) ?? [];
  }

  // Single-key shortcuts, which is only safe while nothing is capturing typing
  // — a dialog is open, or the caret is in a field.
  function onKeydown(event) {
    if (event.metaKey || event.ctrlKey || event.altKey) return;
    if (adding || editing !== null || confirmArchive !== null || confirmRelease !== null) return;
    if (event.target?.closest?.('input, textarea, [contenteditable]')) return;

    if (event.key === 'n') {
      event.preventDefault();
      adding = true;
    }
    if (event.key === '/') {
      event.preventDefault();
      document.getElementById('credential-search')?.focus();
    }
  }
</script>

<svelte:window onkeydown={onKeydown} />

<PageHeader
  title="Credentials"
  description="One account holds the campus session at a time. The router works down this order, skipping any account the gateway has just refused."
>
  {#snippet actions()}
    <Button size="sm" onclick={() => (adding = true)}>
      <PlusIcon class="size-3.5" />
      Add
    </Button>
  {/snippet}
</PageHeader>

<div class="flex flex-col gap-4">
  <!-- The session faceplate. Which account is signed in, for how long, and
       which one takes over next: the three things the old page left the
       operator to work out from a status word and a position column. -->
  <div class="panel bg-etch-soft grid grid-cols-2 gap-px overflow-hidden lg:grid-cols-4">
    <div class="bg-panel flex min-w-0 flex-col gap-1 px-4 py-3">
      <span class="silk">campus session</span>
      <div
        class="readout-lg truncate {active
          ? 'text-good'
          : captiveOnline
            ? 'text-ink'
            : 'text-critical'}"
      >
        {active?.username ?? (captiveOnline ? 'no account' : 'offline')}
      </div>
      <span class="text-ink-faint truncate text-[11px]">
        {#if active && sessionStartedAt}
          holding it for {duration(now - sessionStartedAt)}
        {:else if active}
          holding the session
        {:else if captiveOnline}
          the uplink is open without one
        {:else}
          nothing is signed in
        {/if}
      </span>
    </div>

    <div class="bg-panel flex min-w-0 flex-col gap-1 px-4 py-3">
      <span class="silk">next in line</span>
      <div class="readout-lg text-ink truncate">{next?.username ?? '—'}</div>
      <span class="text-ink-faint truncate text-[11px]">
        {next ? 'takes over if this one stops working' : 'nothing else is available'}
      </span>
    </div>

    <div class="bg-panel flex min-w-0 flex-col gap-1 px-4 py-3">
      <span class="silk">on this account</span>
      <div class="readout-lg text-ink truncate">
        {bytes((active?.today_rx ?? 0) + (active?.today_tx ?? 0))}
      </div>
      <span class="text-ink-faint truncate text-[11px]">today</span>
    </div>

    <div class="bg-panel flex min-w-0 flex-col justify-between gap-1 px-4 py-3">
      <span class="silk">rotation</span>
      <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11.5px]">
        <Status status="good" label={`${counts.ready} ready`} class="text-[11.5px]" />
        <Status status="warning" label={`${counts.cooling} cooling`} class="text-[11.5px]" />
        <Status status="muted" label={`${counts.off} off`} class="text-[11.5px]" />
      </div>
      <Button
        variant="ghost"
        size="sm"
        class="-mx-2 self-start"
        onclick={() => act(() => api.captiveLogin(), 'Checking the campus session')}
      >
        <RotateIcon class="size-3.5" />
        Check now
      </Button>
    </div>
  </div>

  {#if credentials.length === 0}
    <Panel label="accounts">
      <EmptyState>
        No campus accounts yet. Add one and the router will sign in with it the next time the
        session drops.
      </EmptyState>
    </Panel>
  {:else}
    <Panel label={`accounts · ${credentials.length}`} bleed>
      {#snippet actions()}
        {#if credentials.length > 8}
          <div class="relative">
            <SearchIcon
              class="text-ink-faint pointer-events-none absolute top-1/2 left-2 size-3 -translate-y-1/2"
            />
            <Input
              id="credential-search"
              bind:value={query}
              placeholder="filter"
              class="h-7 w-32 pl-6 text-[12px]"
              aria-label="Filter accounts"
            />
          </div>
        {/if}
      {/snippet}

      {#if untidy}
        <div
          class="border-b px-3 py-2 text-[11.5px] flex flex-wrap items-center justify-between gap-2"
        >
          <span class="text-ink-dim">
            Accounts that are ready sit below ones that are spent or switched off, so every cycle
            wastes an attempt before reaching a working one.
          </span>
          <div class="flex flex-none gap-1">
            <Button variant="ghost" size="sm" onclick={() => (hintDismissed = true)}>Ignore</Button>
            <!-- Outline rather than secondary: in daylight the secondary
                 surface is the same white as the panel, which leaves the
                 button reading as plain text. -->
            <Button variant="outline" size="sm" onclick={() => commitOrder(tidyOrder)}>
              Tidy the order
            </Button>
          </div>
        </div>
      {/if}

      {#if visible.length === 0}
        <p class="silk px-4 py-6">nothing matches “{query}”</p>
      {:else}
        <ul class="divide-y">
          {#each visible as credential (credential.id)}
            <CredentialRow
              {credential}
              condition={states.get(credential.id)}
              rank={credentials.indexOf(credential) + 1}
              dragging={draggingId === credential.id}
              expanded={expandedId === credential.id}
              events={eventsByUsername.get(credential.username) ?? []}
              reorderable={!query}
              defaultAllowance={snapshot.router?.limits?.credential_daily ?? 0}
              {window}
              onToggle={(enabled) => toggle(credential, enabled)}
              onSetLimits={(limit, days) =>
                act(() => api.credentialLimits(credential.id, limit, days), 'Allowance saved')}
              onPrefer={() =>
                act(() => api.preferCredential(credential.id), 'Tried first from now on')}
              onArchive={() => (confirmArchive = credential.id)}
              onChangePassword={() => {
                editing = credential.id;
                newSecret = '';
              }}
              onExpand={() => (expandedId = expandedId === credential.id ? 0 : credential.id)}
              onNudge={(delta) => move(credential.id, delta)}
              onDragStart={() => (draggingId = credential.id)}
              onDragEnter={() => dragOver(credential.id)}
              onDragEnd={dropped}
            />
          {/each}
        </ul>
      {/if}
    </Panel>

    <!-- Archiving used to be a one-way door. It is a drawer now, and it loads
         only when opened: retired accounts do not belong on every stream
         frame. -->
    <div>
      <button
        type="button"
        class="text-ink-faint hover:text-ink-dim flex items-center gap-1.5"
        onclick={loadArchived}
        aria-expanded={archivedOpen}
      >
        <ChevronRightIcon class="size-3 transition-transform {archivedOpen ? 'rotate-90' : ''}" />
        <span class="silk">archived</span>
      </button>

      {#if archivedOpen}
        <div class="panel mt-2">
          {#if archived.length === 0}
            <p class="silk px-4 py-4">nothing has been archived</p>
          {:else}
            <ul class="divide-y">
              {#each archived as credential (credential.id)}
                <li class="flex items-center gap-3 px-3 py-2">
                  <span class="min-w-0 flex-1 truncate text-[12.5px]">{credential.username}</span>
                  <span class="readout text-ink-faint flex-none text-[11px]">
                    {bytes((credential.lifetime_rx ?? 0) + (credential.lifetime_tx ?? 0))} moved
                  </span>
                  <Button
                    variant="ghost"
                    size="sm"
                    onclick={async () => {
                      const done = await act(
                        () => api.restoreCredential(credential.id),
                        `${credential.username} is back, switched off`,
                      );
                      if (done !== null) archived = archived.filter((c) => c.id !== credential.id);
                    }}
                  >
                    Restore
                  </Button>
                </li>
              {/each}
            </ul>
          {/if}
        </div>
      {/if}
    </div>
  {/if}
</div>

<p class="sr-only" aria-live="polite">{announcement}</p>

<Dialog.Root bind:open={adding}>
  <Dialog.Content class="sm:max-w-md">
    <Dialog.Header>
      <Dialog.Title>Add accounts</Dialog.Title>
      <Dialog.Description>
        New entries join the end of the rotation. Usernames cannot be changed afterwards, because
        past traffic is attributed to them.
      </Dialog.Description>
    </Dialog.Header>

    <Tabs.Root value="one">
      <Tabs.List class="w-full">
        <Tabs.Trigger value="one" class="flex-1">One</Tabs.Trigger>
        <Tabs.Trigger value="many" class="flex-1">Paste a list</Tabs.Trigger>
      </Tabs.List>

      <Tabs.Content value="one">
        <form onsubmit={addCredential} class="space-y-4 pt-3">
          <div class="space-y-2">
            <Label for="new-username">Username</Label>
            <Input id="new-username" bind:value={newUsername} required autocomplete="off" />
          </div>
          <div class="space-y-2">
            <Label for="new-password">Password</Label>
            <Input
              id="new-password"
              type="password"
              bind:value={newPassword}
              required
              autocomplete="new-password"
            />
          </div>
          <Dialog.Footer>
            <Button type="button" variant="outline" onclick={() => (adding = false)}>Cancel</Button>
            <Button type="submit">Add</Button>
          </Dialog.Footer>
        </form>
      </Tabs.Content>

      <Tabs.Content value="many">
        <div class="space-y-3 pt-3">
          <Label for="bulk">One account per line</Label>
          <Textarea
            id="bulk"
            bind:value={pasted}
            rows={7}
            spellcheck="false"
            class="readout text-[12px]"
            placeholder={'2401030232:password\n2401030223, password\n992401030309\tpassword'}
          />
          <p class="text-ink-faint text-[11px]">
            {parsed.length} account{parsed.length === 1 ? '' : 's'} recognised. A colon, comma, tab
            or space separates the username from the password.
          </p>
          {#if bulkReport}
            <pre
              class="text-critical max-h-24 overflow-auto text-[11px] whitespace-pre-wrap">{bulkReport}</pre>
          {/if}
          <Dialog.Footer>
            <Button type="button" variant="outline" onclick={() => (adding = false)}>Cancel</Button>
            <Button type="button" disabled={parsed.length === 0 || busy} onclick={addMany}>
              {busy ? 'Adding…' : `Add ${parsed.length}`}
            </Button>
          </Dialog.Footer>
        </div>
      </Tabs.Content>
    </Tabs.Root>
  </Dialog.Content>
</Dialog.Root>

<Dialog.Root open={editing !== null} onOpenChange={(open) => !open && (editing = null)}>
  <Dialog.Content class="sm:max-w-md">
    <Dialog.Header>
      <Dialog.Title>Change password</Dialog.Title>
      <Dialog.Description>
        {credentials.find((c) => c.id === editing)?.username ?? ''}, the campus password rather than
        this console's. Saving it clears whatever the gateway last said about the account.
      </Dialog.Description>
    </Dialog.Header>
    <form onsubmit={updatePassword} class="space-y-4">
      <div class="space-y-2">
        <Label for="new-secret">New password</Label>
        <Input
          id="new-secret"
          type="password"
          bind:value={newSecret}
          required
          autocomplete="new-password"
        />
      </div>
      <Dialog.Footer>
        <Button type="button" variant="outline" onclick={() => (editing = null)}>Cancel</Button>
        <Button type="submit">Save</Button>
      </Dialog.Footer>
    </form>
  </Dialog.Content>
</Dialog.Root>

<AlertDialog.Root
  open={confirmRelease !== null}
  onOpenChange={(open) => !open && (confirmRelease = null)}
>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>
        Sign {credentials.find((c) => c.id === confirmRelease)?.username ?? ''} out of the campus portal?
      </AlertDialog.Title>
      <AlertDialog.Description>
        The router gives up this session, so the account is free to sign in from another device.
        {#if next}
          It switches to {next.username} straight away.
        {:else}
          Nothing else is available to take over, so the router will be offline until an account is
          switched back on.
        {/if}
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Keep it</AlertDialog.Cancel>
      <AlertDialog.Action onclick={releaseActive}>Sign out and switch</AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>

<AlertDialog.Root
  open={confirmArchive !== null}
  onOpenChange={(open) => !open && (confirmArchive = null)}
>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>
        Archive {credentials.find((c) => c.id === confirmArchive)?.username ?? ''}?
      </AlertDialog.Title>
      <AlertDialog.Description>
        It leaves the rotation and stops being tried. Its recorded usage is kept, so past traffic
        stays attributed to it, and you can restore it later.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Keep</AlertDialog.Cancel>
      <AlertDialog.Action
        variant="destructive"
        onclick={async () => {
          await act(() => api.archiveCredential(confirmArchive), 'Credential archived');
          confirmArchive = null;
        }}
      >
        Archive
      </AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>
