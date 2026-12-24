import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { validateCatalogDocument, validateCatalogFile } from './validate-catalog.mjs';

const execFileAsync = promisify(execFile);
const THIS_DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(THIS_DIR, '..');
const SCRIPT_PATH = path.join(THIS_DIR, 'validate-catalog.mjs');
const REAL_CATALOG_PATH = path.join(REPO_ROOT, 'catalog.json');

function makeValidEntry(overrides = {}) {
  const id = overrides.id ?? 'demo-plugin';
  const version = overrides.version ?? '1.2.3';
  const tag = overrides.tag ?? `${id}-v${version}`;
  const zipName = `${id}-v${version}-windows-x86_64.zip`;
  const zipSha = 'a'.repeat(64);
  const sumsSha = 'b'.repeat(64);
  const base = `https://github.com/eucli-projects/demo-repo/releases/download/${tag}`;

  const snapshot = {
    id,
    name: 'Demo Plugin',
    description: 'Demo plugin entry',
    version,
    tag,
    protocolVersion: 1,
    tags: ['demo'],
    releaseUrl: `https://github.com/eucli-projects/demo-repo/releases/tag/${tag}`,
    updatedAt: '2026-12-15T13:37:44.0275886Z',
    platforms: {
      'windows-x86_64': {
        executable: `${id}-plugin.exe`,
        fileName: zipName,
        sha256: zipSha,
        sizeBytes: 1024,
        url: `${base}/${zipName}`,
      },
    },
    assets: [
      {
        downloadUrl: `${base}/${zipName}`,
        name: zipName,
        sha256: zipSha,
        sizeBytes: 1024,
      },
      {
        downloadUrl: `${base}/SHA256SUMS.txt`,
        name: 'SHA256SUMS.txt',
        sha256: sumsSha,
        sizeBytes: 106,
      },
    ],
    ...overrides,
  };

  if (overrides.versions === undefined) {
    return {
      ...snapshot,
      versions: [structuredClone(snapshot)],
    };
  }
  return snapshot;
}

function makeValidCatalog(plugins = [makeValidEntry()]) {
  return {
    generatedAt: '2026-12-15T13:37:44.0275886Z',
    plugins,
  };
}

test('repository catalog.json passes full schema and integrity validation', async () => {
  const result = await validateCatalogFile(REAL_CATALOG_PATH);
  assert.deepEqual(result.errors, []);
  assert.ok(result.pluginCount >= 1, 'expected at least 1 catalog plugin');

  const cli = await execFileAsync(process.execPath, [SCRIPT_PATH, REAL_CATALOG_PATH]);
  assert.match(cli.stdout, /OK:.*catalog\.json/i);
});

test('validateCatalogDocument accepts valid multi-plugin sorted catalog with version history', () => {
  const older = makeValidEntry({ id: 'alpha-plugin', version: '1.0.0', versions: null });
  delete older.versions;
  const latest = makeValidEntry({ id: 'alpha-plugin', version: '1.1.0' });
  latest.versions = [older, latest.versions[0]];

  const doc = makeValidCatalog([latest, makeValidEntry({ id: 'beta-plugin', version: '0.1.0' })]);
  const errors = validateCatalogDocument(doc);
  assert.deepEqual(errors, []);
});

test('validateCatalogDocument rejects malformed root, invalid generatedAt, and non-array plugins', () => {
  assert.ok(validateCatalogDocument(null).some((e) => /root.*object/i.test(e)));
  assert.ok(validateCatalogDocument({ generatedAt: 'not-a-date', plugins: [] }).some((e) => /generatedAt/i.test(e)));
  assert.ok(validateCatalogDocument({ generatedAt: '2026-12-15T00:00:00Z', plugins: {} }).some((e) => /plugins.*array/i.test(e)));
});

test('validateCatalogDocument rejects duplicate, unsorted, or unsafe plugin IDs', () => {
  const dup = makeValidCatalog([makeValidEntry({ id: 'dup-a' }), makeValidEntry({ id: 'dup-a' })]);
  assert.ok(validateCatalogDocument(dup).some((e) => /duplicate plugin id/i.test(e)));

  const unsorted = makeValidCatalog([makeValidEntry({ id: 'zeta' }), makeValidEntry({ id: 'alpha' })]);
  assert.ok(validateCatalogDocument(unsorted).some((e) => /sorted ascending by id/i.test(e)));

  const unsafe = makeValidCatalog([makeValidEntry({ id: '../evil' })]);
  assert.ok(validateCatalogDocument(unsafe).some((e) => /invalid plugin id/i.test(e)));
});

test('validateCatalogDocument enforces strict SemVer, tag convention, and protocolVersion >= 1', () => {
  const badVer = makeValidEntry({ version: 'v1.2.3', tag: 'demo-plugin-vv1.2.3' });
  assert.ok(validateCatalogDocument(makeValidCatalog([badVer])).some((e) => /semver/i.test(e)));

  const badTag = makeValidEntry({ tag: 'wrong-tag' });
  assert.ok(validateCatalogDocument(makeValidCatalog([badTag])).some((e) => /tag/i.test(e)));

  const badProto = makeValidEntry({ protocolVersion: 0 });
  assert.ok(validateCatalogDocument(makeValidCatalog([badProto])).some((e) => /protocolVersion/i.test(e)));
});

test('validateCatalogDocument enforces GitHub eucli-projects origin allowlist, sha256 format, and positive sizeBytes', () => {
  const untrusted = makeValidEntry();
  untrusted.platforms['windows-x86_64'].url = 'https://evil.example.com/demo-plugin-v1.2.3-windows-x86_64.zip';
  untrusted.assets[0].downloadUrl = untrusted.platforms['windows-x86_64'].url;
  untrusted.versions[0] = structuredClone({ ...untrusted, versions: undefined });
  delete untrusted.versions[0].versions;
  assert.ok(validateCatalogDocument(makeValidCatalog([untrusted])).some((e) => /allowlist|origin|owner/i.test(e)));

  const wrongOrg = makeValidEntry();
  wrongOrg.platforms['windows-x86_64'].url = 'https://github.com/other-org/demo-repo/releases/download/demo-plugin-v1.2.3/demo-plugin-v1.2.3-windows-x86_64.zip';
  wrongOrg.assets[0].downloadUrl = wrongOrg.platforms['windows-x86_64'].url;
  wrongOrg.versions[0] = structuredClone({ ...wrongOrg, versions: undefined });
  delete wrongOrg.versions[0].versions;
  assert.ok(validateCatalogDocument(makeValidCatalog([wrongOrg])).some((e) => /owner/i.test(e)));

  const badSha = makeValidEntry();
  badSha.platforms['windows-x86_64'].sha256 = 'A'.repeat(64);
  badSha.assets[0].sha256 = 'A'.repeat(64);
  badSha.versions[0].platforms['windows-x86_64'].sha256 = 'A'.repeat(64);
  badSha.versions[0].assets[0].sha256 = 'A'.repeat(64);
  assert.ok(validateCatalogDocument(makeValidCatalog([badSha])).some((e) => /sha256/i.test(e)));

  const badSize = makeValidEntry();
  badSize.platforms['windows-x86_64'].sizeBytes = 0;
  badSize.assets[0].sizeBytes = 0;
  badSize.versions[0].platforms['windows-x86_64'].sizeBytes = 0;
  badSize.versions[0].assets[0].sizeBytes = 0;
  assert.ok(validateCatalogDocument(makeValidCatalog([badSize])).some((e) => /sizeBytes/i.test(e)));
});

test('validateCatalogDocument detects drift between platforms[] and assets[]', () => {
  const drift = makeValidEntry();
  drift.assets[0].sha256 = 'c'.repeat(64);
  drift.versions[0].assets[0].sha256 = 'c'.repeat(64);
  assert.ok(validateCatalogDocument(makeValidCatalog([drift])).some((e) => /asset.*mismatch|sha256/i.test(e)));
});

test('validateCatalogDocument detects missing, duplicate, or drifted versions[] snapshots', () => {
  const emptyHistory = makeValidEntry({ versions: [] });
  assert.ok(validateCatalogDocument(makeValidCatalog([emptyHistory])).some((e) => /versions.*non-empty/i.test(e)));

  const dupHistory = makeValidEntry();
  dupHistory.versions.push(structuredClone(dupHistory.versions[0]));
  assert.ok(validateCatalogDocument(makeValidCatalog([dupHistory])).some((e) => /duplicate version/i.test(e)));

  const driftedHistory = makeValidEntry();
  driftedHistory.versions[0].protocolVersion = 2;
  assert.ok(validateCatalogDocument(makeValidCatalog([driftedHistory])).some((e) => /snapshot.*mismatch/i.test(e)));
});

test('CLI fails fast with non-zero exit code on invalid JSON file', async () => {
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), 'cp-catalog-test-'));
  const badPath = path.join(tmpDir, 'bad.json');
  try {
    await fs.writeFile(badPath, '{ invalid json', 'utf8');
    await assert.rejects(
      () => execFileAsync(process.execPath, [SCRIPT_PATH, badPath]),
      (err) => err.code === 1 && /invalid json/i.test(`${err.stderr}\n${err.stdout}`),
    );
  } finally {
    await fs.rm(tmpDir, { recursive: true, force: true });
  }
});
