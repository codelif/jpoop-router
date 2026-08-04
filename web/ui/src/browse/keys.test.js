import assert from 'node:assert/strict';
import test from 'node:test';

import { resolveKey, swallows } from './keys.js';

const press = (key, extra = {}) => ({ key, target: { tagName: 'DIV' }, ...extra });
const inField = (key) => press(key, { target: { tagName: 'INPUT' } });

test('a modal owns the keyboard entirely', () => {
  // Including Escape: the dialog closes itself, and handling it here as well
  // would clear the filter on the page behind it at the same time.
  for (const key of ['ArrowDown', 'Enter', 'Escape', '/', 'Backspace']) {
    assert.equal(resolveKey(press(key), { dialogOpen: true }), null, key);
  }
});

test('a modified key belongs to the browser', () => {
  // Ctrl-F is find, Cmd-L is the address bar, Alt-Left is back. Swallowing any
  // of them to move a selection would be worse than not having shortcuts.
  assert.equal(resolveKey(press('/', { ctrlKey: true })), null);
  assert.equal(resolveKey(press('ArrowLeft', { altKey: true })), null);
  assert.equal(resolveKey(press('k', { metaKey: true })), null);
});

test('typing in a field keeps its own keys', () => {
  // Otherwise a filename with a slash in the name is impossible to type, and
  // backspace navigates out of the folder instead of correcting a typo.
  assert.equal(resolveKey(inField('/')), null);
  assert.equal(resolveKey(inField('Backspace')), null);
  assert.equal(resolveKey(inField('j')), null);
});

test('arrows and enter still reach the list from the filter', () => {
  // Type two letters, arrow down, enter — without that the filter is a dead
  // end that has to be escaped from before it is useful.
  assert.equal(resolveKey(inField('ArrowDown')), 'next');
  assert.equal(resolveKey(inField('ArrowUp')), 'previous');
  assert.equal(resolveKey(inField('Enter')), 'open');
});

test('escape means give the field up, then clear the filter', () => {
  assert.equal(resolveKey(inField('Escape')), 'blur');
  assert.equal(resolveKey(press('Escape')), 'clear');
});

test('the list keys map to list actions', () => {
  assert.equal(resolveKey(press('ArrowDown')), 'next');
  assert.equal(resolveKey(press('j')), 'next');
  assert.equal(resolveKey(press('k')), 'previous');
  assert.equal(resolveKey(press('Enter')), 'open');
  assert.equal(resolveKey(press('ArrowRight')), 'open');
  assert.equal(resolveKey(press('Backspace')), 'up');
  assert.equal(resolveKey(press('ArrowLeft')), 'up');
  assert.equal(resolveKey(press('/')), 'filter');
  assert.equal(resolveKey(press('Home')), 'first');
  assert.equal(resolveKey(press('End')), 'last');
  assert.equal(resolveKey(press('q')), null);
});

test('every action that would scroll or navigate is swallowed', () => {
  // ArrowDown scrolls, Backspace is history-back in some browsers, "/" opens
  // quick-find. Acting on one and letting the browser act too does both.
  for (const action of ['next', 'previous', 'up', 'first', 'last', 'filter', 'open']) {
    assert.equal(swallows(action), true, action);
  }
  // The two that must not be: blur and clear leave the page alone.
  assert.equal(swallows('clear'), false);
  assert.equal(swallows('blur'), false);
});
