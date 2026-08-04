import assert from 'node:assert/strict';
import test from 'node:test';

import { dateTime } from './format.js';

test('dateTime omits the current year', () => {
  const date = new Date();
  date.setMonth(1, 3);
  date.setHours(14, 5, 0, 0);
  const timestamp = Math.floor(date.getTime() / 1000);

  assert.equal(
    dateTime(timestamp),
    date.toLocaleString([], {
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    }),
  );
});

test('dateTime includes a historical year', () => {
  const date = new Date(2020, 1, 3, 14, 5);
  const timestamp = Math.floor(date.getTime() / 1000);

  assert.equal(
    dateTime(timestamp),
    date.toLocaleString([], {
      year: 'numeric',
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    }),
  );
});
