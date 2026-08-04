import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { promisify } from 'node:util';
import { brotliDecompress, gunzip } from 'node:zlib';
import test from 'node:test';

const decompressBrotli = promisify(brotliDecompress);
const decompressGzip = promisify(gunzip);

const lazyViews = [
  'Clients',
  'Uplink',
  'Credentials',
  'Usage',
  'Events',
  'Control',
  'Maintenance',
  'Account',
];

function closure(manifest, entry, includeDynamic) {
  const found = new Set();
  const pending = [entry];

  while (pending.length) {
    const key = pending.pop();
    if (found.has(key)) continue;
    found.add(key);

    const chunk = manifest[key];
    pending.push(...(chunk?.imports ?? []));
    if (includeDynamic) pending.push(...(chunk?.dynamicImports ?? []));
  }

  return found;
}

test('admin views remain isolated dynamic chunks', async () => {
  const manifest = JSON.parse(await readFile('dist/.vite/manifest.json', 'utf8'));
  const adminEager = closure(manifest, 'admin.html', false);
  const adminReachable = closure(manifest, 'admin.html', true);
  const publicReachable = closure(manifest, 'index.html', true);

  for (const name of lazyViews) {
    const key = `src/views/${name}.svelte`;
    assert.equal(manifest[key]?.isDynamicEntry, true, `${name} is not a dynamic entry`);
    assert.equal(adminReachable.has(key), true, `${name} is not reachable from admin`);
    assert.equal(adminEager.has(key), false, `${name} leaked into the eager admin graph`);
    assert.equal(publicReachable.has(key), false, `${name} leaked into the public entry`);
  }
});

test('precompressed JavaScript matches the final Vite output', async () => {
  const manifest = JSON.parse(await readFile('dist/.vite/manifest.json', 'utf8'));
  const path = `dist/${manifest['admin.html'].file}`;
  const identity = await readFile(path);

  assert.deepEqual(await decompressBrotli(await readFile(`${path}.br`)), identity);
  assert.deepEqual(await decompressGzip(await readFile(`${path}.gz`)), identity);
  assert.equal(identity.includes('__VITE_PRELOAD__'), false);
});
