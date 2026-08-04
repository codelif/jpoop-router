import assert from 'node:assert/strict';
import { existsSync, readFileSync } from 'node:fs';
import { test } from 'node:test';

const read = (path) => readFileSync(new URL(path, import.meta.url), 'utf8');

test('font faces use pinned CDN files with bundled fallbacks', () => {
  const files = [read('./plex-sans.css'), read('./app.css'), read('./browse/browse.css')];
  for (const css of files) {
    assert.doesNotMatch(css, /@import\s+['"]@fontsource/);
    const sources = [...css.matchAll(/url\('([^']+)'\)/g)].map((match) => match[1]);
    for (let index = 0; index < sources.length; index += 2) {
      const cdn = sources[index];
      const local = sources[index + 1];
      assert.match(cdn, /^https:\/\/cdn\.jsdelivr\.net\/npm\/@fontsource(?:-variable)?\/[^@]+@5\.3\.0\/files\/.+\.woff2$/);
      assert.match(local, /^@fontsource(?:-variable)?\/[^/]+\/files\/.+\.woff2$/);
      assert.equal(cdn.slice(cdn.lastIndexOf('/') + 1), local.slice(local.lastIndexOf('/') + 1));
      assert.ok(existsSync(new URL(`../node_modules/${local}`, import.meta.url)), `missing ${local}`);
    }
  }
});

test('pages declare only their required IBM Plex Mono weights', () => {
  const weights = (css) => [...css.matchAll(/font-family: 'IBM Plex Mono';[\s\S]*?font-weight: (\d+);/g)]
    .map((match) => Number(match[1]));
  assert.deepEqual(weights(read('./app.css')), [400, 500, 600]);
  assert.deepEqual(weights(read('./browse/browse.css')), [400, 600]);
});

test('sans subsets retain their ranges and HTML has no CDN bootstrap', () => {
  const sans = read('./plex-sans.css');
  assert.equal((sans.match(/@font-face/g) || []).length, 6);
  assert.equal((sans.match(/unicode-range:/g) || []).length, 6);
  for (const html of [read('../index.html'), read('../admin.html')]) {
    assert.doesNotMatch(html, /cdn\.jsdelivr\.net|preconnect/);
    // The shells reach for nothing at load. The one exception is the link
    // preview, which has to name this site absolutely to be resolved at all,
    // and is read by scrapers rather than fetched by the page.
    for (const url of html.match(/https?:\/\/[^"'\s]+/g) ?? []) {
      assert.match(url, /^https:\/\/router\.jpoop\.in\//);
    }
  }
});

test('build precompresses HTML regardless of the general size threshold', () => {
  const config = read('../vite.config.js');
  assert.match(config, /raw\.length < 1024 && !name\.endsWith\('\.html'\)/);
  // The shells and the favicon: neither is a Rollup output, so neither is
  // picked up from the bundle the way the hashed assets are.
  assert.match(config, /\['index\.html', 'admin\.html', 'logo\.svg'\]/);
  assert.match(config, /writeFileSync\(\s*`dist\/\$\{name\}\.br`/);
});
