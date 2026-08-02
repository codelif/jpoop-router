<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as DropdownMenu from '$lib/components/ui/dropdown-menu/index.js';
  import * as AlertDialog from '$lib/components/ui/alert-dialog/index.js';
  import * as Dialog from '$lib/components/ui/dialog/index.js';
  import { Button, buttonVariants } from '$lib/components/ui/button/index.js';
  import { Badge } from '$lib/components/ui/badge/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import EllipsisIcon from '@lucide/svelte/icons/ellipsis';
  import PlusIcon from '@lucide/svelte/icons/plus';
  import { api } from '$lib/api.js';
  import { bytes, dateTime, credentialStatus } from '$lib/format.js';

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

  const archiving = $derived(
    confirmArchive ? (credentials.find((c) => c.id === confirmArchive) ?? null) : null,
  );
  const renaming = $derived(editing ? (credentials.find((c) => c.id === editing) ?? null) : null);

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

  async function updatePassword(event) {
    event.preventDefault();
    if (!renaming) return;
    const saved = await act(
      () =>
        api.saveCredential({
          id: renaming.id,
          username: renaming.username,
          password: newSecret,
          enabled: Boolean(renaming.enabled),
        }),
      'Password updated',
    );
    if (saved) {
      newSecret = '';
      editing = null;
    }
  }
</script>

<PageHeader
  title="Credentials"
  description="Tried in order from the preferred entry. Passwords are stored encrypted and never displayed."
>
  {#snippet actions()}
    <Button size="sm" onclick={() => (adding = true)}>
      <PlusIcon class="size-3.5" />
      Add credential
    </Button>
  {/snippet}
</PageHeader>

{#if credentials.length === 0}
  <Card.Root><Card.Content class="px-0">
    <EmptyState>No captive-portal accounts have been added yet.</EmptyState>
  </Card.Content></Card.Root>
{:else}
  <div class="grid gap-3">
    {#each credentials as credential, index (credential.id)}
      {@const state = credentialStatus(credential.last_status)}
      <Card.Root class={credential.id === activeId ? 'border-good/50' : ''}>
        <Card.Content class="flex flex-wrap items-center gap-4">
          <span class="text-muted-foreground tnum w-6 flex-none text-sm">{index + 1}</span>

          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-2">
              <strong class="font-medium">{credential.username}</strong>
              {#if credential.id === activeId}
                <Badge variant="secondary">in use</Badge>
              {/if}
              {#if credential.id === preferredId && credential.id !== activeId}
                <Badge variant="outline">tried first</Badge>
              {/if}
              {#if !credential.enabled}
                <Badge variant="outline" class="text-muted-foreground">disabled</Badge>
              {/if}
            </div>

            <div class="text-muted-foreground mt-1 flex flex-wrap items-center gap-2 text-xs">
              <Status status={state.status} label={state.label} class="text-xs" />
              <span>·</span>
              <span>last worked {dateTime(credential.last_success_at)}</span>
            </div>

            {#if credential.last_error}
              <p
                class="text-muted-foreground mt-1 text-xs italic"
                title="Reported by the captive portal"
              >
                {credential.last_error}
              </p>
            {/if}
          </div>

          <div class="flex-none text-right">
            <div class="tnum text-sm font-medium">
              {bytes((credential.today_rx ?? 0) + (credential.today_tx ?? 0))}
            </div>
            <div class="text-muted-foreground text-xs">today</div>
            <div class="text-muted-foreground tnum text-xs">
              {bytes((credential.lifetime_rx ?? 0) + (credential.lifetime_tx ?? 0))} total
            </div>
          </div>

          <DropdownMenu.Root>
            <DropdownMenu.Trigger>
              {#snippet child({ props })}
                <Button
                  {...props}
                  variant="ghost"
                  size="icon"
                  aria-label={`Actions for ${credential.username}`}
                >
                  <EllipsisIcon class="size-4" />
                </Button>
              {/snippet}
            </DropdownMenu.Trigger>
            <DropdownMenu.Content align="end">
              <DropdownMenu.Item
                disabled={index === 0}
                onSelect={() => act(() => api.moveCredential(credential.id, 'up'))}
              >
                Move earlier
              </DropdownMenu.Item>
              <DropdownMenu.Item
                disabled={index === credentials.length - 1}
                onSelect={() => act(() => api.moveCredential(credential.id, 'down'))}
              >
                Move later
              </DropdownMenu.Item>
              <DropdownMenu.Item
                disabled={credential.id === preferredId}
                onSelect={() => act(() => api.preferCredential(credential.id), 'Preference saved')}
              >
                Try first
              </DropdownMenu.Item>
              <DropdownMenu.Separator />
              <DropdownMenu.Item
                onSelect={() => {
                  editing = credential.id;
                  newSecret = '';
                }}
              >
                Change password
              </DropdownMenu.Item>
              <DropdownMenu.Item
                onSelect={() =>
                  act(
                    () => api.toggleCredential(credential.id, !credential.enabled),
                    credential.enabled ? 'Credential disabled' : 'Credential enabled',
                  )}
              >
                {credential.enabled ? 'Disable' : 'Enable'}
              </DropdownMenu.Item>
              <DropdownMenu.Separator />
              <DropdownMenu.Item
                variant="destructive"
                disabled={credential.id === activeId}
                onSelect={() => (confirmArchive = credential.id)}
              >
                Archive
              </DropdownMenu.Item>
            </DropdownMenu.Content>
          </DropdownMenu.Root>
        </Card.Content>
      </Card.Root>
    {/each}
  </div>
{/if}

<Dialog.Root bind:open={adding}>
  <Dialog.Content class="sm:max-w-md">
    <Dialog.Header>
      <Dialog.Title>New credential</Dialog.Title>
      <Dialog.Description>
        New entries join the end of the rotation. Usernames cannot be changed afterwards, because
        past traffic is attributed to them — replace an account by archiving it and adding its
        successor.
      </Dialog.Description>
    </Dialog.Header>
    <form onsubmit={addCredential} class="space-y-4">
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
  </Dialog.Content>
</Dialog.Root>

<Dialog.Root open={renaming !== null} onOpenChange={(v) => !v && (editing = null)}>
  <Dialog.Content class="sm:max-w-md">
    <Dialog.Header>
      <Dialog.Title>Change password</Dialog.Title>
      <Dialog.Description>
        {renaming?.username ?? ''} — the portal password, not this console's.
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

<AlertDialog.Root open={archiving !== null} onOpenChange={(v) => !v && (confirmArchive = null)}>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>Archive {archiving?.username ?? ''}?</AlertDialog.Title>
      <AlertDialog.Description>
        It leaves the rotation and stops being tried. Its recorded usage is kept, so past traffic
        stays attributed to it.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Keep</AlertDialog.Cancel>
      <AlertDialog.Action
        class={buttonVariants({ variant: 'destructive' })}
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
