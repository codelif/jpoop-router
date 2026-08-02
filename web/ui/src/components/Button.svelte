<script>
  let {
    variant = 'default',
    size = 'default',
    type = 'button',
    disabled = false,
    busy = false,
    onclick,
    children,
    ...rest
  } = $props();
</script>

<button
  {type}
  class="btn {variant} {size}"
  disabled={disabled || busy}
  aria-busy={busy || undefined}
  {onclick}
  {...rest}
>
  {@render children()}
</button>

<style>
  .btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 6px;
    padding: 6px 11px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--line-strong);
    background: var(--surface-2);
    color: var(--ink-1);
    font-size: 12px;
    cursor: pointer;
    white-space: nowrap;
    transition: background 0.12s ease, border-color 0.12s ease;
  }

  .btn:hover:not(:disabled) {
    background: var(--surface-3);
  }

  .btn:disabled {
    opacity: 0.45;
    cursor: not-allowed;
  }

  .btn.primary {
    background: var(--accent);
    border-color: var(--accent);
    color: #fff;
  }

  .btn.primary:hover:not(:disabled) {
    filter: brightness(1.08);
  }

  /* Destructive actions are outlined rather than filled: a solid red button
     invites the click it is warning about. */
  .btn.danger {
    color: var(--critical);
    border-color: color-mix(in oklab, var(--critical) 45%, var(--line-strong));
    background: transparent;
  }

  .btn.danger:hover:not(:disabled) {
    background: color-mix(in oklab, var(--critical) 12%, transparent);
  }

  .btn.ghost {
    background: transparent;
    border-color: transparent;
    color: var(--ink-2);
  }

  .btn.ghost:hover:not(:disabled) {
    background: var(--surface-2);
    color: var(--ink-1);
  }

  .btn.small {
    padding: 3px 7px;
    font-size: 11px;
  }
</style>
