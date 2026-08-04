<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import * as AlertDialog from '$lib/components/ui/alert-dialog/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import LogOutIcon from '@lucide/svelte/icons/log-out';
  import QrCode from '$lib/components/qr-code.svelte';
  import { api } from '$lib/api.js';
  import { dateTime, since } from '$lib/format.js';

  let { snapshot, act, onSignOut } = $props();

  let current = $state('');
  let next = $state('');
  let confirm = $state('');
  let changing = $state(false);

  let sessions = $state(null);
  let loadingSessions = $state(true);
  let confirmRevokeAll = $state(false);
  let confirmRevoke = $state(null);

  async function revokeOne() {
    const result = await act(() => api.revokeSession(confirmRevoke), 'Session signed out');
    confirmRevoke = null;
    // Revoking the session this page is using leaves the cookie cleared, so
    // there is nothing to go back to but the sign-in screen.
    if (result?.self) location.reload();
    else await loadSessions();
  }

  async function loadSessions() {
    loadingSessions = true;
    sessions = (await act(() => api.sessions())) ?? [];
    loadingSessions = false;
  }

  $effect(() => {
    loadSessions();
  });

  async function changePassword(event) {
    event.preventDefault();
    changing = true;
    const result = await act(
      () => api.changePassword(current, next, confirm),
      'Password changed, signing out',
    );
    changing = false;
    if (result) {
      current = next = confirm = '';
      // Every session was revoked, including this one.
      setTimeout(() => location.reload(), 900);
    }
  }

  const remote = $derived(snapshot.router?.remote_mode ?? 'none');
  const totpEnrolled = $derived(Boolean(snapshot.router?.totp_enrolled));

  // Enrolment is two steps on purpose: the secret is not written to disk until
  // a code proves the authenticator actually holds it. Saving on the first
  // step would lock the account behind a factor that might have been scanned
  // by nothing, recoverable only by editing auth.json on the router.
  let totpPassword = $state('');
  let totpCode = $state('');
  let enrolling = $state(null);
  let busy2fa = $state(false);

  async function beginEnrolment(event) {
    event.preventDefault();
    busy2fa = true;
    enrolling = await act(() => api.totpBegin(totpPassword));
    busy2fa = false;
    totpPassword = '';
  }

  async function confirmEnrolment(event) {
    event.preventDefault();
    busy2fa = true;
    const done = await act(() => api.totpConfirm(totpCode), 'Two-factor authentication enabled');
    busy2fa = false;
    if (done) {
      enrolling = null;
      totpCode = '';
    }
  }

  async function disableTotp(event) {
    event.preventDefault();
    busy2fa = true;
    const done = await act(
      () => api.totpDisable(totpPassword, totpCode),
      'Two-factor authentication removed',
    );
    busy2fa = false;
    if (done) {
      totpPassword = '';
      totpCode = '';
    }
  }
</script>

<PageHeader title="Account" description="This console's own credentials and sessions." />

<div class="grid gap-4 lg:grid-cols-2">
  <Card.Root>
    <Card.Header>
      <Card.Title>Administrator password</Card.Title>
      <Card.Description>
        Changing it signs out every session, including this one.
      </Card.Description>
    </Card.Header>
    <Card.Content>
      <form onsubmit={changePassword} class="space-y-4">
        <div class="space-y-2">
          <Label for="current">Current password</Label>
          <Input
            id="current"
            type="password"
            bind:value={current}
            required
            autocomplete="current-password"
          />
        </div>
        <div class="space-y-2">
          <Label for="next">New password</Label>
          <Input
            id="next"
            type="password"
            bind:value={next}
            required
            minlength={12}
            autocomplete="new-password"
          />
          <p class="text-muted-foreground text-xs">At least twelve characters.</p>
        </div>
        <div class="space-y-2">
          <Label for="confirm">Confirm new password</Label>
          <Input
            id="confirm"
            type="password"
            bind:value={confirm}
            required
            minlength={12}
            autocomplete="new-password"
          />
        </div>
        <Button type="submit" disabled={changing}>
          {changing ? 'Changing…' : 'Change password'}
        </Button>
      </form>
    </Card.Content>
  </Card.Root>

  <Card.Root>
    <Card.Header>
      <Card.Title>This session</Card.Title>
    </Card.Header>
    <Card.Content class="space-y-3">
      <p class="text-muted-foreground text-sm">
        {#if remote === 'none'}
          The console is reachable on the LAN only, so a forgotten session stays on this network.
        {:else}
          The console is reachable remotely over {remote}, so signing out everywhere is worth doing
          when you are finished.
        {/if}
      </p>
      <div class="flex flex-wrap gap-2">
        <Button variant="outline" size="sm" onclick={onSignOut}>Sign out</Button>
        <Button variant="outline" size="sm" onclick={() => (confirmRevokeAll = true)}>
          Sign out everywhere
        </Button>
      </div>
    </Card.Content>
  </Card.Root>

  <Card.Root class="lg:col-span-2">
    <Card.Header>
      <Card.Title>Two-factor authentication</Card.Title>
      <Card.Description>
        A code from an authenticator app, asked for after the password. The password alone stops
        being enough to sign in.
      </Card.Description>
    </Card.Header>
    <Card.Content>
      {#if totpEnrolled}
        <p class="mb-4 text-sm">A second factor is enrolled.</p>
        <form onsubmit={disableTotp} class="grid max-w-md gap-4 sm:grid-cols-2">
          <div class="space-y-2">
            <Label for="totp-off-password">Password</Label>
            <Input
              id="totp-off-password"
              type="password"
              bind:value={totpPassword}
              required
              autocomplete="current-password"
            />
          </div>
          <div class="space-y-2">
            <Label for="totp-off-code">Current code</Label>
            <Input
              id="totp-off-code"
              bind:value={totpCode}
              required
              inputmode="numeric"
              pattern="[0-9]*"
              maxlength={6}
              class="tnum"
              autocomplete="one-time-code"
            />
          </div>
          <div class="sm:col-span-2">
            <Button type="submit" variant="outline" disabled={busy2fa}>
              Remove the second factor
            </Button>
            <p class="text-muted-foreground mt-2 text-xs">
              Both are required, so a stolen session cannot strip the factor protecting the
              account from it.
            </p>
          </div>
        </form>
      {:else if enrolling}
        <div class="flex flex-col gap-6 sm:flex-row">
          <div class="flex-none">
            <QrCode value={enrolling.uri} label="Scan this with your authenticator app" />
          </div>
          <div class="min-w-0 flex-1 space-y-4">
            <div>
              <p class="text-sm">Scan this with your authenticator app, then enter a code it shows.</p>
              <p class="text-muted-foreground mt-2 text-xs">Or enter the key by hand:</p>
              <code class="bg-muted mt-1 block rounded px-2 py-1 font-mono text-xs break-all">
                {enrolling.secret}
              </code>
            </div>
            <form onsubmit={confirmEnrolment} class="space-y-2">
              <Label for="totp-code">Code from the app</Label>
              <Input
                id="totp-code"
                bind:value={totpCode}
                required
                inputmode="numeric"
                pattern="[0-9]*"
                maxlength={6}
                class="tnum max-w-40"
                autocomplete="one-time-code"
              />
              <div class="flex gap-2 pt-1">
                <Button type="submit" disabled={busy2fa}>Confirm</Button>
                <Button type="button" variant="outline" onclick={() => (enrolling = null)}>
                  Cancel
                </Button>
              </div>
              <p class="text-muted-foreground text-xs">
                Nothing is stored until a code proves the app holds the key.
              </p>
            </form>
          </div>
        </div>
      {:else}
        <form onsubmit={beginEnrolment} class="max-w-md space-y-4">
          <div class="space-y-2">
            <Label for="totp-password">Confirm your password to begin</Label>
            <Input
              id="totp-password"
              type="password"
              bind:value={totpPassword}
              required
              autocomplete="current-password"
            />
          </div>
          <Button type="submit" disabled={busy2fa}>Set up two-factor</Button>
        </form>
      {/if}
    </Card.Content>
  </Card.Root>

  <Card.Root class="lg:col-span-2">
    <Card.Header>
      <Card.Title>Active sessions</Card.Title>
      <Card.Description>Every browser currently signed in to this console.</Card.Description>
      <Card.Action>
        <Button variant="outline" size="sm" onclick={loadSessions} disabled={loadingSessions}>
          <RefreshCwIcon class="size-3.5" />
          Refresh
        </Button>
      </Card.Action>
    </Card.Header>
    <Card.Content class="px-0">
      {#if loadingSessions}
        <div class="space-y-3 px-6 py-4">
          {#each Array(3) as _, i (i)}
            <Skeleton class="h-8" />
          {/each}
        </div>
      {:else if (sessions ?? []).length === 0}
        <EmptyState>No sessions are recorded.</EmptyState>
      {:else}
        <div class="overflow-x-auto stack-table">
          <Table.Root>
            <Table.Header>
              <Table.Row>
                <Table.Head>Source</Table.Head>
                <Table.Head>Browser</Table.Head>
                <Table.Head>Signed in</Table.Head>
                <Table.Head>Last seen</Table.Head>
                <Table.Head>Expires</Table.Head>
                <Table.Head class="w-10"><span class="sr-only">Actions</span></Table.Head>
              </Table.Row>
            </Table.Header>
            <Table.Body>
              {#each sessions as session (session.id)}
                <Table.Row>
                  <Table.Cell class="tnum font-mono text-xs">{session.source || '—'}</Table.Cell>
                  <Table.Cell data-label="Browser" class="max-w-0">
                    <span class="text-muted-foreground block truncate text-xs"
                      title={session.user_agent}>{session.user_agent || '—'}</span
                    >
                  </Table.Cell>
                  <Table.Cell data-label="Signed in" class="tnum whitespace-nowrap">
                    {dateTime(session.created_at)}
                  </Table.Cell>
                  <Table.Cell data-label="Last seen" class="text-muted-foreground whitespace-nowrap">
                    {since(session.last_seen_at)}
                  </Table.Cell>
                  <Table.Cell data-label="Expires" class="tnum whitespace-nowrap">
                    {dateTime(session.expires_at)}
                  </Table.Cell>
                  <Table.Cell class="text-right">
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label="Sign this session out"
                      title="Sign this session out"
                      onclick={() => (confirmRevoke = session.id)}
                    >
                      <LogOutIcon class="size-4" />
                    </Button>
                  </Table.Cell>
                </Table.Row>
              {/each}
            </Table.Body>
          </Table.Root>
        </div>
      {/if}
    </Card.Content>
  </Card.Root>
</div>

<AlertDialog.Root open={confirmRevoke !== null} onOpenChange={(v) => !v && (confirmRevoke = null)}>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>Sign this session out?</AlertDialog.Title>
      <AlertDialog.Description>
        That browser will need to sign in again. If it is this one, you will be returned to the
        sign-in screen.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
      <AlertDialog.Action variant="outline" onclick={revokeOne}>
        Sign out
      </AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>

<AlertDialog.Root bind:open={confirmRevokeAll}>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>Sign out everywhere?</AlertDialog.Title>
      <AlertDialog.Description>
        Every session is revoked, including this one. You will need to sign in again.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
      <AlertDialog.Action
        variant="outline"
        onclick={async () => {
          await act(() => api.revokeAllSessions());
          location.reload();
        }}
      >
        Sign out everywhere
      </AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>
