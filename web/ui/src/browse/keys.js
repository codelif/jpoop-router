/**
 * The keyboard map.
 *
 * A file browser is a list you walk, and walking a list with a mouse is slower
 * than walking it with the arrow keys — this is the one interaction where a
 * keyboard is plainly better, so it gets one.
 *
 * Kept out of the component because the awkward part is not the shortcuts, it
 * is knowing when *not* to act: a dialog is open, or the visitor is typing, and
 * either way the page must not swallow the key. That judgement is worth a
 * function with a name and a test rather than a condition buried in a handler.
 */

/** Elements whose keystrokes belong to them, not to the page. */
function typing(target) {
  if (!target) return false;
  const tag = target.tagName;
  return (
    tag === 'INPUT' ||
    tag === 'TEXTAREA' ||
    tag === 'SELECT' ||
    target.isContentEditable === true
  );
}

/**
 * Resolves a keydown to an action, or null to leave it alone.
 *
 * Returns the action rather than performing it, so the caller keeps every
 * decision about what "open" means and this stays testable without a DOM.
 */
export function resolveKey(event, { dialogOpen = false } = {}) {
  // A modal owns the keyboard entirely. Escape included: the dialog closes
  // itself, and handling it here too would clear the filter behind it.
  if (dialogOpen) return null;

  // A shortcut with a modifier is the browser's or the operating system's —
  // Cmd-L, Ctrl-F, Alt-Left are all things people mean for something else.
  if (event.ctrlKey || event.metaKey || event.altKey) return null;

  const inField = typing(event.target);

  // The one key that means something while typing: give the field up.
  if (event.key === 'Escape') return inField ? 'blur' : 'clear';

  if (inField) {
    // Arrows still move the selection from inside the filter, so you can type
    // two letters and go straight down to what you were looking for without
    // reaching for the mouse. Everything else belongs to the field.
    if (event.key === 'ArrowDown') return 'next';
    if (event.key === 'ArrowUp') return 'previous';
    if (event.key === 'Enter') return 'open';
    return null;
  }

  switch (event.key) {
    case 'ArrowDown':
    case 'j':
      return 'next';
    case 'ArrowUp':
    case 'k':
      return 'previous';
    case 'Enter':
    case 'ArrowRight':
      return 'open';
    case 'Backspace':
    case 'ArrowLeft':
      return 'up';
    case 'Home':
      return 'first';
    case 'End':
      return 'last';
    case '/':
      return 'filter';
    default:
      return null;
  }
}

/** Actions that would otherwise scroll the page or navigate history. */
const SWALLOW = new Set(['next', 'previous', 'up', 'first', 'last', 'filter', 'open']);

export function swallows(action) {
  return SWALLOW.has(action);
}
