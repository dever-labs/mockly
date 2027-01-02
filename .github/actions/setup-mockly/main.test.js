// Tests of main.js's version resolution, with fetch replaced by a fake
// GitHub: node --test .github/actions/setup-mockly/main.test.js
'use strict';

const test = require('node:test');
const assert = require('node:assert');
const { resolveInstallVersion } = require('./main.js');

const BIN = 'mockly-linux-amd64';
const RELEASES = 'https://github.com/dever-labs/mockly/releases';
const API = 'https://api.github.com/repos/dever-labs/mockly/releases';

// fakeGitHub serves the github.com latest redirect for `latest`, a HEAD of
// each asset in `assets` (tag -> names), and the API's release list.
function fakeGitHub({ latest, assets, releases }) {
  const calls = [];
  const fetch = async (url, opts = {}) => {
    calls.push(`${opts.method || 'GET'} ${url}`);
    if (url === `${RELEASES}/latest`) {
      return { ok: true, status: 200, url: `${RELEASES}/tag/${latest}` };
    }
    if (url.startsWith(`${RELEASES}/download/`)) {
      const [tag, name] = url.slice(`${RELEASES}/download/`.length).split('/');
      const ok = (assets[tag] || []).includes(name);
      return { ok, status: ok ? 200 : 404 };
    }
    if (url === `${API}?per_page=10`) {
      return { ok: true, status: 200, json: async () => releases };
    }
    throw new Error(`unexpected fetch ${url}`);
  };
  return { fetch, calls };
}

function release(tag, names, extra = {}) {
  return { tag_name: tag, draft: false, prerelease: false, assets: names.map((name) => ({ name })), ...extra };
}

async function withFetch(fake, fn) {
  const saved = global.fetch;
  global.fetch = fake.fetch;
  try {
    return await fn();
  } finally {
    global.fetch = saved;
  }
}

test('latest with its binaries is installed, without listing the releases', async () => {
  const fake = fakeGitHub({ latest: 'v0.19.0', assets: { 'v0.19.0': [BIN, 'checksums.txt'] } });
  assert.strictEqual(await withFetch(fake, () => resolveInstallVersion('latest', BIN)), 'v0.19.0');
  assert.ok(!fake.calls.some((c) => c.startsWith(`GET ${API}`)), fake.calls.join('\n'));
});

test('latest without its binaries yet falls back to the newest release that has them', async () => {
  const fake = fakeGitHub({
    latest: 'v0.19.0',
    assets: { 'v0.19.0': ['checksums.txt'], 'v0.18.0': [BIN, 'checksums.txt'] },
    releases: [
      release('v0.19.0', ['checksums.txt']),
      release('v0.19.0-rc.1', [BIN, 'checksums.txt'], { prerelease: true }),
      release('v0.18.1', ['mockly-darwin-arm64', 'checksums.txt']),
      release('v0.18.0', [BIN, 'checksums.txt']),
      release('v0.17.0', [BIN, 'checksums.txt']),
    ],
  });
  assert.strictEqual(await withFetch(fake, () => resolveInstallVersion('latest', BIN)), 'v0.18.0');
});

test('latest fails when no recent release has the binary', async () => {
  const fake = fakeGitHub({ latest: 'v0.19.0', assets: {}, releases: [release('v0.19.0', [])] });
  await assert.rejects(withFetch(fake, () => resolveInstallVersion('latest', BIN)), /v0\.19\.0, has no mockly-linux-amd64 yet/);
});

test('a pinned version is used as it is', async () => {
  const fake = fakeGitHub({ latest: 'v0.19.0', assets: {} });
  assert.strictEqual(await withFetch(fake, () => resolveInstallVersion('v0.17.0', BIN)), 'v0.17.0');
  assert.deepStrictEqual(fake.calls, []);
});
