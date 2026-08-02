<script>
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
  import { bytes, dateTime, credentialStatus } from '../lib/format.js';

  let { snapshot, act } = $props();

  let adding = $state(false);
  let newUsername = $state('');
  let newPassword = $state('');
  let editing = $state(null);
  let newSecret = $state('');
  let confirmArchive = $state(null);

  const credentials = $derived(snapshot.credentials ?? []);
  const activeId = $derived(Number(snapshot.runtime?.active_credential_id ?? 0));
  const preferredId = $derived(Number(snapshot.runtime?.preferred_credential_id ?? 0));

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

  async function updatePassword(credential, event) {
    event.preventDefault();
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
</script>

<header class="page-head">
  <div>
    <h1>Credentials</h1>
    <p class="sub">
      Tried in order from the preferred entry. Passwords are stored encrypted and
      never displayed.
    </p>
  </div>
  <Button variant="primary" size="small" onclick={() => (adding = !adding)}>
    {#snippet children()}{adding ? 'Cancel' : 'Add credential'}{/snippet}
  </Button>
</header>

{#if adding}
  <Card title="New credential">
    {#snippet children()}
      <form class="add" onsubmit={addCredential}>
        <label>
          <span>Username</span>
          <!-- svelte-ignore a11y_autofocus -->
          <input bind:value={newUsername} required autocomplete="off" autofocus />
        </label>
        <label>
          <span>Password</span>
          <input type="password" bind:value={newPassword} required autocomplete="new-password" />
        </label>
        <Button type="submit" variant="primary">
          {#snippet children()}Add{/snippet}
        </Button>
      </form>
      <p class="note">
        New entries join the end of the rotation. Usernames cannot be changed
        afterwards, because past traffic is attributed to them — replace an
        account by archiving it and adding its successor.
      </p>
    {/snippet}
  </Card>
{/if}

<div class="list">
  {#each credentials as credential, index (credential.id)}
    {@const state = credentialStatus(credential.last_status)}
    <article class="row" class:active={credential.id === activeId}>
      <div class="rank tnum">{index + 1}</div>

      <div class="identity">
        <div class="name">
          <strong>{credential.username}</strong>
          {#if credential.id === activeId}<span class="tag accent">in use</span>{/if}
          {#if credential.id === preferredId && credential.id !== activeId}
            <span class="tag">tried first</span>
          {/if}
          {#if !credential.enabled}<span class="tag muted">disabled</span>{/if}
        </div>
        <div class="meta">
          <Status status={state.status} label={state.label} />
          <span class="sep">·</span>
          <span>last worked {dateTime(credential.last_success_at)}</span>
        </div>
        {#if credential.last_error}
          <p class="portal-message" title="Reported by the captive portal">
            {credential.last_error}
          </p>
        {/if}
      </div>

      <div class="usage">
        <span class="usage-value tnum">
          {bytes((credential.today_rx ?? 0) + (credential.today_tx ?? 0))}
        </span>
        <span class="usage-label">today</span>
        <span class="usage-lifetime tnum">
          {bytes((credential.lifetime_rx ?? 0) + (credential.lifetime_tx ?? 0))} total
        </span>
      </div>

      <div class="actions">
        {#if editing === credential.id}
          <form class="secret" onsubmit={(e) => updatePassword(credential, e)}>
            <!-- svelte-ignore a11y_autofocus -->
            <input
              type="password"
              bind:value={newSecret}
              placeholder="New password"
              autocomplete="new-password"
              required
              autofocus
              aria-label={`New password for ${credential.username}`}
            />
            <Button size="small" type="submit" variant="primary">
              {#snippet children()}Save{/snippet}
            </Button>
            <Button size="small" variant="ghost" onclick={() => (editing = null)}>
              {#snippet children()}Cancel{/snippet}
            </Button>
          </form>
        {:else if confirmArchive === credential.id}
          <span class="confirm">Archive {credential.username}?</span>
          <Button
            size="small"
            variant="danger"
            onclick={async () => {
              await act(() => api.archiveCredential(credential.id), 'Credential archived');
              confirmArchive = null;
            }}
          >
            {#snippet children()}Archive{/snippet}
          </Button>
          <Button size="small" variant="ghost" onclick={() => (confirmArchive = null)}>
            {#snippet children()}Keep{/snippet}
          </Button>
        {:else}
          <Button
            size="small"
            variant="ghost"
            disabled={index === 0}
            onclick={() => act(() => api.moveCredential(credential.id, 'up'))}
            aria-label={`Move ${credential.username} earlier`}
          >
            {#snippet children()}↑{/snippet}
          </Button>
          <Button
            size="small"
            variant="ghost"
            disabled={index === credentials.length - 1}
            onclick={() => act(() => api.moveCredential(credential.id, 'down'))}
            aria-label={`Move ${credential.username} later`}
          >
            {#snippet children()}↓{/snippet}
          </Button>
          <Button
            size="small"
            disabled={credential.id === preferredId || !credential.enabled}
            onclick={() => act(() => api.preferCredential(credential.id), 'Preference updated')}
          >
            {#snippet children()}Try first{/snippet}
          </Button>
          <Button
            size="small"
            onclick={() => {
              editing = credential.id;
              newSecret = '';
            }}
          >
            {#snippet children()}Password{/snippet}
          </Button>
          <Button
            size="small"
            variant="ghost"
            onclick={() =>
              act(
                () => api.toggleCredential(credential.id, !credential.enabled),
                credential.enabled ? 'Disabled' : 'Enabled',
              )}
          >
            {#snippet children()}{credential.enabled ? 'Disable' : 'Enable'}{/snippet}
          </Button>
          <Button
            size="small"
            variant="danger"
            disabled={credential.id === activeId}
            onclick={() => (confirmArchive = credential.id)}
            title={credential.id === activeId
              ? 'This credential holds the current portal session'
              : ''}
          >
            {#snippet children()}Archive{/snippet}
          </Button>
        {/if}
      </div>
    </article>
  {:else}
    <p class="empty">No credentials are configured. Add one to enable captive login.</p>
  {/each}
</div>

<style>
  .page-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
    margin-bottom: 14px;
  }

  h1 {
    font-size: 17px;
    font-weight: 600;
  }

  .sub {
    color: var(--ink-3);
    font-size: 12px;
    margin-top: 2px;
    max-width: 62ch;
  }

  .add {
    display: flex;
    gap: 10px;
    align-items: flex-end;
    flex-wrap: wrap;
  }

  .add label {
    display: grid;
    gap: 4px;
  }

  .add span {
    color: var(--ink-2);
    font-size: 11px;
  }

  input {
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    padding: 6px 9px;
    font-size: 12.5px;
  }

  .note {
    color: var(--ink-3);
    font-size: 11.5px;
    margin-top: 10px;
    max-width: 68ch;
    line-height: 1.5;
  }

  .list {
    display: grid;
    gap: 8px;
    margin-top: 12px;
  }

  .row {
    display: grid;
    grid-template-columns: 26px minmax(0, 1fr) auto auto;
    gap: 14px;
    align-items: center;
    background: var(--surface-1);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 11px 14px;
  }

  .row.active {
    border-color: color-mix(in oklab, var(--accent) 45%, var(--line));
  }

  .rank {
    color: var(--ink-3);
    font-size: 12px;
    text-align: center;
  }

  .name {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
  }

  .name strong {
    font-size: 13px;
    font-weight: 600;
  }

  .tag {
    font-size: 9.5px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    border: 1px solid var(--line-strong);
    color: var(--ink-3);
    border-radius: 3px;
    padding: 1px 4px;
  }

  .tag.accent {
    color: var(--accent);
    border-color: color-mix(in oklab, var(--accent) 45%, transparent);
  }

  .meta {
    display: flex;
    align-items: center;
    gap: 7px;
    color: var(--ink-3);
    font-size: 11px;
    margin-top: 3px;
  }

  .sep {
    opacity: 0.5;
  }

  .portal-message {
    color: var(--ink-2);
    font-size: 11px;
    margin-top: 4px;
    padding-left: 9px;
    border-left: 2px solid var(--line-strong);
    max-width: 70ch;
  }

  .usage {
    display: grid;
    justify-items: end;
    gap: 0;
    line-height: 1.3;
  }

  .usage-value {
    font-size: 13px;
    font-weight: 600;
  }

  .usage-label,
  .usage-lifetime {
    color: var(--ink-3);
    font-size: 10.5px;
  }

  .actions {
    display: flex;
    gap: 4px;
    align-items: center;
    flex-wrap: wrap;
    justify-content: flex-end;
  }

  .secret {
    display: flex;
    gap: 5px;
    align-items: center;
  }

  .secret input {
    width: 160px;
  }

  .confirm {
    font-size: 11.5px;
    color: var(--ink-2);
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
    padding: 20px 0;
  }

  @media (max-width: 900px) {
    .row {
      grid-template-columns: 22px minmax(0, 1fr);
    }

    .usage,
    .actions {
      grid-column: 2;
      justify-items: start;
      justify-content: flex-start;
    }
  }
</style>
