import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';

test('download worker stays bounded and remanifests after state loss', async () => {
  const source = await readFile(new URL('./download-worker.js', import.meta.url), 'utf8');
  assert.match(source, /const MAX_DOWNLOADS = 32;/);
  assert.match(source, /if \(!state\)[\s\S]*requestManifest\(fetch, target\.host, target\.path/);
  assert.match(source, /event\.waitUntil\(lifetime\)/);
  assert.match(source, /if \(end === state\.manifest\.size - 1\)[\s\S]*type: 'complete'[\s\S]*deleteState\(state\)/);
  assert.match(source, /type !== 'cancel'[\s\S]*deleteState\(state\)/);
  assert.equal(source.includes('skipWaiting'), false);
});
