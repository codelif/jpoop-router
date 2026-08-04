<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Badge } from '$lib/components/ui/badge/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
  import { api } from '$lib/api.js';
  import { bytes, dateTime, duration } from '$lib/format.js';

  let { act } = $props();

  let firmware = $state(null);
  let backups = $state(null);
  let loading = $state(true);
  let now = $state(Math.floor(Date.now() / 1000));

  async function load() {
    loading = true;
    const [f, b] = await Promise.all([act(() => api.firmware()), act(() => api.backups())]);
    firmware = f;
    backups = b?.backups ?? [];
    loading = false;
  }

  $effect(() => {
    load();
  });

  // The confirmation window is a countdown, so it has to tick on its own —
  // a deadline that only moves when the page is reloaded is not a countdown.
  $effect(() => {
    const timer = setInterval(() => (now = Math.floor(Date.now() / 1000)), 1000);
    return () => clearInterval(timer);
  });

  const pending = $derived(firmware?.pending ?? null);
  const remaining = $derived(pending ? Math.max(0, pending.deadline - now) : 0);
</script>

<PageHeader
  title="Maintenance"
  description="Firmware and backups, reported only. Both are applied from routerctl on the router itself."
>
  {#snippet actions()}
    <Button variant="outline" size="sm" onclick={load} disabled={loading}>
      <RefreshCwIcon class="size-3.5" />
      Refresh
    </Button>
  {/snippet}
</PageHeader>

{#if pending}
  <div
    class="border-warning/40 bg-warning/10 mb-6 flex items-start gap-3 rounded-lg border p-4"
    role="status"
  >
    <TriangleAlertIcon class="text-warning mt-0.5 size-4 flex-none" />
    <div class="min-w-0 flex-1 text-sm">
      <strong class="font-medium">A firmware change is waiting to be confirmed.</strong>
      {#if remaining > 0}
        It reverts and the router reboots in
        <span class="tnum font-medium">{duration(remaining)}</span> unless confirmed.
      {:else}
        The window has passed; the watchdog should have reverted it.
      {/if}
      <span class="text-muted-foreground mt-1 block text-xs">
        Applied {dateTime(pending.applied_at)}{pending.actor ? ` by ${pending.actor}` : ''}
        {pending.uplink ? ` · watching ${pending.uplink}` : ''}
      </span>
      <code class="bg-muted mt-2 inline-block rounded px-1.5 py-0.5 font-mono text-xs">
        sudo routerctl firmware confirm
      </code>
    </div>
  </div>
{/if}

<div class="grid gap-4 lg:grid-cols-2">
  <Card.Root>
    <Card.Header>
      <Card.Title>Firmware</Card.Title>
      <Card.Description>
        Managed files and whether what is installed matches what is expected.
      </Card.Description>
    </Card.Header>
    <Card.Content class="px-0">
      {#if loading}
        <div class="space-y-3 px-6"><Skeleton class="h-8" /><Skeleton class="h-8" /></div>
      {:else if !firmware?.managed}
        <EmptyState>
          Firmware is not managed on this router. Set <code class="font-mono">firmware.manage</code>
          in site.toml to change that.
        </EmptyState>
      {:else if (firmware.files ?? []).length === 0}
        <EmptyState>No firmware files are configured.</EmptyState>
      {:else}
        <div class="overflow-x-auto">
          <Table.Root>
            <Table.Header>
              <Table.Row>
                <Table.Head>File</Table.Head>
                <Table.Head>State</Table.Head>
                <Table.Head class="hidden text-right sm:table-cell">Checksum</Table.Head>
              </Table.Row>
            </Table.Header>
            <Table.Body>
              {#each firmware.files as file (file.target)}
                <Table.Row>
                  <Table.Cell class="font-mono text-xs">{file.target}</Table.Cell>
                  <Table.Cell>
                    <Status
                      status={file.matches ? 'good' : file.installed ? 'warning' : 'muted'}
                      label={file.installed
                        ? file.matches
                          ? 'installed'
                          : 'differs'
                        : 'not installed'}
                    />
                    {#if file.diverted}
                      <Badge variant="outline" class="ml-2">diverted</Badge>
                    {/if}
                  </Table.Cell>
                  <Table.Cell class="text-muted-foreground hidden text-right font-mono text-[10px] sm:table-cell">
                    {(file.actual_sha256 || file.expected_sha256 || '—').slice(0, 12)}
                  </Table.Cell>
                </Table.Row>
              {/each}
            </Table.Body>
          </Table.Root>
        </div>
        {#if firmware.note}
          <p class="text-muted-foreground px-6 pt-3 text-xs">{firmware.note}</p>
        {/if}
      {/if}
    </Card.Content>
  </Card.Root>

  <Card.Root>
    <Card.Header>
      <Card.Title>Backups</Card.Title>
      <Card.Description>
        Taken automatically before any credential change. They stay on the router, and the console
        reports what exists but cannot read one out.
      </Card.Description>
    </Card.Header>
    <Card.Content class="px-0">
      {#if loading}
        <div class="space-y-3 px-6"><Skeleton class="h-8" /><Skeleton class="h-8" /></div>
      {:else if (backups ?? []).length === 0}
        <EmptyState>No backups have been taken yet.</EmptyState>
      {:else}
        <div class="max-h-80 overflow-auto">
          <Table.Root>
            <Table.Header>
              <Table.Row>
                <Table.Head>Name</Table.Head>
                <Table.Head class="text-right">Size</Table.Head>
                <Table.Head class="text-right">Taken</Table.Head>
              </Table.Row>
            </Table.Header>
            <Table.Body>
              {#each backups as backup (backup.name)}
                <Table.Row>
                  <Table.Cell class="font-mono text-xs">{backup.name}</Table.Cell>
                  <Table.Cell class="tnum text-right whitespace-nowrap">
                    {bytes(backup.size)}
                  </Table.Cell>
                  <Table.Cell class="tnum text-right whitespace-nowrap">
                    {dateTime(backup.at)}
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
