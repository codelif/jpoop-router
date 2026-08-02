<script>
  let { title = '', hint = '', dense = false, children, actions } = $props();
</script>

<section class="card" class:dense>
  {#if title || actions}
    <header>
      <div class="titles">
        <h2>{title}</h2>
        {#if hint}<p class="hint">{hint}</p>{/if}
      </div>
      {#if actions}<div class="actions">{@render actions()}</div>{/if}
    </header>
  {/if}
  <div class="body">
    {@render children()}
  </div>
</section>

<style>
  .card {
    background: var(--surface-1);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    min-width: 0;
  }

  header {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 12px;
    padding: 11px 14px;
    border-bottom: 1px solid var(--line);
  }

  h2 {
    font-size: 12px;
    font-weight: 600;
    letter-spacing: 0.01em;
  }

  .hint {
    color: var(--ink-3);
    font-size: 11px;
    margin-top: 1px;
  }

  .actions {
    display: flex;
    gap: 6px;
    flex: none;
  }

  .body {
    padding: 14px;
    min-width: 0;
  }

  .dense .body {
    padding: 0;
  }
</style>
