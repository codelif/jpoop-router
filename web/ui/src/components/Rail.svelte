<script>
  import Status from './Status.svelte';

  let { view = 'overview', onNavigate, router = {}, connection = 'live' } = $props();

  const items = [
    { id: 'overview', label: 'Overview', glyph: 'M3 12h4l3-7 4 14 3-7h4' },
    { id: 'clients', label: 'Clients', glyph: 'M4 19v-1a4 4 0 014-4h8a4 4 0 014 4v1M12 4a3.5 3.5 0 100 7 3.5 3.5 0 000-7' },
    { id: 'uplink', label: 'Uplink', glyph: 'M12 19h.01M5 13a10 10 0 0114 0M8.5 16a6 6 0 017 0' },
    { id: 'credentials', label: 'Credentials', glyph: 'M15 7a4 4 0 11-3.9 5H7v3H4v-3l3.1-3H11A4 4 0 0115 7z' },
    { id: 'usage', label: 'Usage', glyph: 'M4 20V10M10 20V4M16 20v-7M22 20H2' },
    { id: 'events', label: 'Events', glyph: 'M5 5h14M5 12h14M5 19h9' },
    { id: 'control', label: 'Control', glyph: 'M12 15a3 3 0 100-6 3 3 0 000 6zM4 12h2m12 0h2M12 4v2m0 12v2' },
  ];
</script>

<nav class="rail" aria-label="Sections">
  <div class="brand">
    <span class="mark" aria-hidden="true"></span>
    <span class="names">
      <strong>{router.hostname || 'router'}</strong>
      <small>{router.site || 'pi-router'}</small>
    </span>
  </div>

  <ul>
    {#each items as item}
      <li>
        <button
          type="button"
          class:active={view === item.id}
          aria-current={view === item.id ? 'page' : undefined}
          onclick={() => onNavigate(item.id)}
        >
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d={item.glyph} fill="none" stroke="currentColor" stroke-width="1.6"
              stroke-linecap="round" stroke-linejoin="round" />
          </svg>
          {item.label}
        </button>
      </li>
    {/each}
  </ul>

  <div class="foot">
    <Status
      status={connection === 'live' ? 'good' : 'warning'}
      label={connection === 'live' ? 'Live' : 'Reconnecting'}
      title={connection === 'live'
        ? 'Receiving updates from the router'
        : 'The update stream dropped; values may be stale'}
    />
    <span class="version">{router.version || ''}</span>
  </div>
</nav>

<style>
  .rail {
    width: var(--rail);
    flex: none;
    background: var(--surface-1);
    border-right: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    padding: 12px 10px;
    gap: 14px;
    position: sticky;
    top: 0;
    height: 100vh;
  }

  .brand {
    display: flex;
    align-items: center;
    gap: 9px;
    padding: 2px 6px 0;
    min-width: 0;
  }

  .mark {
    width: 9px;
    height: 9px;
    border-radius: 2px;
    background: var(--accent);
    flex: none;
  }

  .names {
    display: flex;
    flex-direction: column;
    min-width: 0;
    line-height: 1.25;
  }

  .names strong {
    font-size: 13px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .names small {
    color: var(--ink-3);
    font-size: 10px;
  }

  ul {
    list-style: none;
    margin: 0;
    padding: 0;
    display: grid;
    gap: 1px;
    flex: 1;
    align-content: start;
  }

  button {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 9px;
    padding: 7px 8px;
    background: none;
    border: 0;
    border-radius: var(--radius-sm);
    color: var(--ink-2);
    cursor: pointer;
    text-align: left;
    font-size: 12.5px;
  }

  button:hover {
    background: var(--surface-2);
    color: var(--ink-1);
  }

  button.active {
    background: var(--surface-3);
    color: var(--ink-1);
    font-weight: 500;
  }

  svg {
    width: 15px;
    height: 15px;
    flex: none;
    opacity: 0.85;
  }

  .foot {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 8px 6px 0;
    border-top: 1px solid var(--line);
  }

  .version {
    color: var(--ink-3);
    font-size: 10px;
    font-family: var(--mono);
    overflow: hidden;
    text-overflow: ellipsis;
  }

  /* Below the breakpoint the rail becomes a horizontal strip: a router console
     is often opened on a phone precisely because the network is misbehaving. */
  @media (max-width: 760px) {
    .rail {
      width: 100%;
      height: auto;
      position: static;
      flex-direction: row;
      align-items: center;
      border-right: 0;
      border-bottom: 1px solid var(--line);
      overflow-x: auto;
      gap: 10px;
    }

    .brand {
      padding: 0;
    }

    ul {
      grid-auto-flow: column;
      grid-auto-columns: max-content;
      gap: 2px;
      flex: none;
    }

    button svg {
      display: none;
    }

    .foot {
      border-top: 0;
      padding: 0;
      margin-left: auto;
    }

    .version {
      display: none;
    }
  }
</style>
