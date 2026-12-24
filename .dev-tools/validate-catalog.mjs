import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ALLOWED_OWNER = 'eucli-projects';
const ALLOWED_DOWNLOAD_HOSTS = new Set([
  'github.com',
  'objects.githubusercontent.com',
  'release-assets.githubusercontent.com',
  'raw.githubusercontent.com',
]);

const SAFE_ID_RE = /^[a-z0-9][a-z0-9._-]*$/;
const SEMVER_STRICT_RE = /^\d+\.\d+\.\d+$/;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;
const PLATFORM_KEY_RE = /^[a-z0-9]+-[a-z0-9_]+$/;
const ISO_TIMESTAMP_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function isNonEmptyString(value) {
  return typeof value === 'string' && value.trim().length > 0;
}

function isPositiveSafeInt(value) {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isValidIsoTimestamp(value) {
  return typeof value === 'string' && ISO_TIMESTAMP_RE.test(value) && !Number.isNaN(Date.parse(value));
}

function isSafeSingleSegment(value) {
  return isNonEmptyString(value) && !value.includes('/') && !value.includes('\\') && value !== '.' && value !== '..';
}

function validateDownloadUrl(rawUrl, expectedFileName, ctx, errors) {
  if (!isNonEmptyString(rawUrl)) {
    errors.push(`${ctx}: URL must be a non-empty string`);
    return;
  }
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    errors.push(`${ctx}: invalid URL "${rawUrl}"`);
    return;
  }
  if (parsed.protocol !== 'https:') {
    errors.push(`${ctx}: download URL must use https ("${rawUrl}")`);
    return;
  }
  const host = parsed.hostname.toLowerCase();
  if (!ALLOWED_DOWNLOAD_HOSTS.has(host)) {
    errors.push(`${ctx}: host "${host}" rejected by GitHub origin allowlist`);
    return;
  }
  if (host === 'github.com') {
    const segments = parsed.pathname.split('/').filter(Boolean);
    if (segments.length < 6 || segments[0].toLowerCase() !== ALLOWED_OWNER) {
      errors.push(`${ctx}: download owner "${segments[0] ?? ''}" must match "${ALLOWED_OWNER}"`);
      return;
    }
    if (segments[2] !== 'releases' || segments[3] !== 'download') {
      errors.push(`${ctx}: github.com asset URL must point to /releases/download/ ("${rawUrl}")`);
    }
  }
  if (isNonEmptyString(expectedFileName) && !parsed.pathname.endsWith(`/${expectedFileName}`)) {
    errors.push(`${ctx}: URL path does not end with "/${expectedFileName}"`);
  }
}

function validateReleaseUrl(rawUrl, expectedTag, ctx, errors) {
  if (!isNonEmptyString(rawUrl)) {
    errors.push(`${ctx}.releaseUrl: must be a non-empty string`);
    return;
  }
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    errors.push(`${ctx}.releaseUrl: invalid URL "${rawUrl}"`);
    return;
  }
  const host = parsed.hostname.toLowerCase();
  const segments = parsed.pathname.split('/').filter(Boolean);
  if (parsed.protocol !== 'https:' || host !== 'github.com') {
    errors.push(`${ctx}.releaseUrl: must be an https://github.com/ URL`);
    return;
  }
  if (segments.length !== 5 || segments[0].toLowerCase() !== ALLOWED_OWNER || segments[2] !== 'releases' || segments[3] !== 'tag') {
    errors.push(`${ctx}.releaseUrl: must match https://github.com/${ALLOWED_OWNER}/<repo>/releases/tag/<tag>`);
    return;
  }
  if (isNonEmptyString(expectedTag) && segments[4] !== expectedTag) {
    errors.push(`${ctx}.releaseUrl: tag "${segments[4]}" does not match entry tag "${expectedTag}"`);
  }
}

function validatePluginSnapshot(entry, ctx, errors) {
  if (!isPlainObject(entry)) {
    errors.push(`${ctx}: must be a JSON object`);
    return;
  }

  if (!isNonEmptyString(entry.id) || !SAFE_ID_RE.test(entry.id) || entry.id.includes('..')) {
    errors.push(`${ctx}.id: invalid plugin id "${entry.id}"`);
  }
  if (!isNonEmptyString(entry.name)) {
    errors.push(`${ctx}.name: must be a non-empty string`);
  }
  if (entry.description !== undefined && typeof entry.description !== 'string') {
    errors.push(`${ctx}.description: must be a string when present`);
  }
  if (!isNonEmptyString(entry.version) || !SEMVER_STRICT_RE.test(entry.version)) {
    errors.push(`${ctx}.version: must be strict 3-segment SemVer x.y.z (got "${entry.version}")`);
  }
  if (!isNonEmptyString(entry.tag)) {
    errors.push(`${ctx}.tag: must be a non-empty string`);
  } else if (isNonEmptyString(entry.id) && isNonEmptyString(entry.version) && entry.tag !== `${entry.id}-v${entry.version}`) {
    errors.push(`${ctx}.tag: expected "${entry.id}-v${entry.version}", got "${entry.tag}"`);
  }
  if (!Number.isInteger(entry.protocolVersion) || entry.protocolVersion < 1) {
    errors.push(`${ctx}.protocolVersion: must be an integer >= 1 (got ${JSON.stringify(entry.protocolVersion)})`);
  }
  if (!isValidIsoTimestamp(entry.updatedAt)) {
    errors.push(`${ctx}.updatedAt: must be a valid ISO-8601 timestamp (got "${entry.updatedAt}")`);
  }
  if (entry.tags !== undefined) {
    if (!Array.isArray(entry.tags) || !entry.tags.every(isNonEmptyString)) {
      errors.push(`${ctx}.tags: must be an array of non-empty strings`);
    }
  }
  validateReleaseUrl(entry.releaseUrl, entry.tag, ctx, errors);

  const assetByName = new Map();
  if (!Array.isArray(entry.assets) || entry.assets.length === 0) {
    errors.push(`${ctx}.assets: must be a non-empty array`);
  } else {
    entry.assets.forEach((asset, idx) => {
      const actx = `${ctx}.assets[${idx}]`;
      if (!isPlainObject(asset)) {
        errors.push(`${actx}: must be a JSON object`);
        return;
      }
      if (!isSafeSingleSegment(asset.name)) {
        errors.push(`${actx}.name: must be a single-segment filename`);
      } else if (assetByName.has(asset.name)) {
        errors.push(`${actx}.name: duplicate asset name "${asset.name}"`);
      } else {
        assetByName.set(asset.name, asset);
      }
      validateDownloadUrl(asset.downloadUrl, asset.name, `${actx}.downloadUrl`, errors);
      if (typeof asset.sha256 !== 'string' || !SHA256_HEX_RE.test(asset.sha256)) {
        errors.push(`${actx}.sha256: must be 64-char lowercase hex`);
      }
      if (!isPositiveSafeInt(asset.sizeBytes)) {
        errors.push(`${actx}.sizeBytes: must be a positive integer`);
      }
    });
  }

  if (!isPlainObject(entry.platforms) || Object.keys(entry.platforms).length === 0) {
    errors.push(`${ctx}.platforms: must be a non-empty object`);
  } else {
    for (const [platKey, art] of Object.entries(entry.platforms)) {
      const pctx = `${ctx}.platforms["${platKey}"]`;
      if (!PLATFORM_KEY_RE.test(platKey)) {
        errors.push(`${pctx}: invalid platform key "${platKey}"`);
      }
      if (!isPlainObject(art)) {
        errors.push(`${pctx}: must be a JSON object`);
        continue;
      }
      if (!isSafeSingleSegment(art.fileName)) {
        errors.push(`${pctx}.fileName: must be a single-segment filename`);
      }
      if (!isSafeSingleSegment(art.executable)) {
        errors.push(`${pctx}.executable: must be a single-segment executable name`);
      }
      validateDownloadUrl(art.url, art.fileName, `${pctx}.url`, errors);
      if (typeof art.sha256 !== 'string' || !SHA256_HEX_RE.test(art.sha256)) {
        errors.push(`${pctx}.sha256: must be 64-char lowercase hex`);
      }
      if (!isPositiveSafeInt(art.sizeBytes)) {
        errors.push(`${pctx}.sizeBytes: must be a positive integer`);
      }

      const matchingAsset = assetByName.get(art.fileName);
      if (!matchingAsset) {
        errors.push(`${pctx}: fileName "${art.fileName}" has no corresponding entry in assets[]`);
      } else {
        if (matchingAsset.downloadUrl !== art.url) {
          errors.push(`${pctx}: url mismatch with assets["${art.fileName}"].downloadUrl`);
        }
        if (matchingAsset.sha256 !== art.sha256) {
          errors.push(`${pctx}: sha256 mismatch with assets["${art.fileName}"].sha256`);
        }
        if (matchingAsset.sizeBytes !== art.sizeBytes) {
          errors.push(`${pctx}: sizeBytes mismatch with assets["${art.fileName}"].sizeBytes`);
        }
      }
    }
  }
}

function canonicalSnapshotFields(entry) {
  return JSON.stringify({
    id: entry.id,
    version: entry.version,
    tag: entry.tag,
    protocolVersion: entry.protocolVersion,
    releaseUrl: entry.releaseUrl,
    platforms: entry.platforms,
    assets: entry.assets,
  });
}

export function validateCatalogDocument(doc) {
  const errors = [];
  if (!isPlainObject(doc)) {
    errors.push('catalog root must be a JSON object');
    return errors;
  }
  if (!isValidIsoTimestamp(doc.generatedAt)) {
    errors.push(`generatedAt must be a valid ISO-8601 timestamp (got ${JSON.stringify(doc.generatedAt)})`);
  }
  if (!Array.isArray(doc.plugins)) {
    errors.push('plugins must be an array');
    return errors;
  }

  const seenPluginIds = new Set();
  let previousId = null;

  doc.plugins.forEach((plugin, idx) => {
    const ctx = `plugins[${idx}]`;
    validatePluginSnapshot(plugin, ctx, errors);
    if (!isPlainObject(plugin)) {
      return;
    }

    if (isNonEmptyString(plugin.id)) {
      if (seenPluginIds.has(plugin.id)) {
        errors.push(`${ctx}.id: duplicate plugin id "${plugin.id}"`);
      } else {
        seenPluginIds.add(plugin.id);
      }
      if (previousId !== null && plugin.id.localeCompare(previousId, 'en') < 0) {
        errors.push(`${ctx}.id: plugins[] must be sorted ascending by id ("${plugin.id}" after "${previousId}")`);
      }
      previousId = plugin.id;
    }

    if (!Array.isArray(plugin.versions) || plugin.versions.length === 0) {
      errors.push(`${ctx}.versions: must be a non-empty array`);
      return;
    }

    const seenVersions = new Set();
    let matchedCurrent = null;
    plugin.versions.forEach((snapshot, vIdx) => {
      const vctx = `${ctx}.versions[${vIdx}]`;
      validatePluginSnapshot(snapshot, vctx, errors);
      if (!isPlainObject(snapshot)) {
        return;
      }
      if (isNonEmptyString(plugin.id) && snapshot.id !== plugin.id) {
        errors.push(`${vctx}.id: expected "${plugin.id}", got "${snapshot.id}"`);
      }
      if (isNonEmptyString(snapshot.version)) {
        if (seenVersions.has(snapshot.version)) {
          errors.push(`${vctx}.version: duplicate version "${snapshot.version}" in versions[]`);
        } else {
          seenVersions.add(snapshot.version);
        }
        if (snapshot.version === plugin.version) {
          matchedCurrent = snapshot;
        }
      }
    });

    if (!matchedCurrent) {
      errors.push(`${ctx}.versions: current version "${plugin.version}" is missing from versions[]`);
    } else if (canonicalSnapshotFields(plugin) !== canonicalSnapshotFields(matchedCurrent)) {
      errors.push(`${ctx}.versions: current top-level entry snapshot mismatch with versions["${plugin.version}"]`);
    }
  });

  return errors;
}

export async function validateCatalogFile(filePath) {
  const resolved = path.resolve(filePath);
  const raw = await fs.readFile(resolved, 'utf8');
  let doc;
  try {
    doc = JSON.parse(raw);
  } catch (err) {
    return {
      path: resolved,
      pluginCount: 0,
      errors: [`Invalid JSON in ${resolved}: ${err.message}`],
    };
  }
  const errors = validateCatalogDocument(doc);
  return {
    path: resolved,
    pluginCount: Array.isArray(doc?.plugins) ? doc.plugins.length : 0,
    errors,
  };
}

async function main() {
  const target = process.argv[2] ?? 'catalog.json';
  const result = await validateCatalogFile(target);
  if (result.errors.length > 0) {
    console.error(`FAIL: ${result.path} (${result.errors.length} error(s)):`);
    for (const err of result.errors) {
      console.error(`  - ${err}`);
    }
    process.exitCode = 1;
    return;
  }
  console.log(`OK: ${result.path} validated (${result.pluginCount} plugin(s), 0 errors)`);
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((err) => {
    console.error(`FAIL: ${err.message}`);
    process.exitCode = 1;
  });
}
