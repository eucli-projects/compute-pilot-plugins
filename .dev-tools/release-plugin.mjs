#!/usr/bin/env node
/**
 * compute-pilot-plugins 场景插件发布包装脚本（遵循三层解耦发布体系规范）
 *
 * 职责边界：
 *   - 源码树纯只读：所有编译产物、ZIP 封装包与临时模板均输出到系统临时目录，绝不污染仓库；
 *   - 先离线自检：校验 plugin.json、三段式正式 SemVer、编译独立插件进程、执行 --version / --manifest 实机探测、
 *     校验压缩包白名单入口且禁含运行/私有目录、生成 SHA256SUMS.txt；
 *   - 零 GitHub API / 零密钥：全部远端索引预检、Release 上传、仓内 catalog.json 原子更新与回滚交由 `eucli-release` 执行。
 */
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import crypto from 'node:crypto'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const REPO_ROOT = path.resolve(__dirname, '..')
const SEMVER_STRICT = /^\d+\.\d+\.\d+$/
const FORBIDDEN_SEGMENTS = new Set(['data', 'management', '.git', 'node_modules', 'dist'])

function parseArgs(argv) {
  const opts = {
    id: 'comfyui-colab',
    target: 'compute-pilot-plugins',
    dryRun: false,
    offlineOnly: false,
    force: false,
    platform: 'windows-x86_64',
    outDir: '',
  }
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i]
    if (a === '--dry-run') opts.dryRun = true
    else if (a === '--offline-only') opts.offlineOnly = true
    else if (a === '--force') opts.force = true
    else if (a === '--id' && argv[i + 1]) opts.id = argv[++i]
    else if (a === '--target' && argv[i + 1]) opts.target = argv[++i]
    else if (a === '--out-dir' && argv[i + 1]) opts.outDir = path.resolve(argv[++i])
    else if (a === '--help' || a === '-h') {
      console.log('Usage: node .dev-tools/release-plugin.mjs --id <plugin-id> [--target compute-pilot-plugins] [--dry-run] [--offline-only] [--force] [--out-dir <dir>]')
      process.exit(0)
    } else {
      throw new Error(`未知参数: ${a}`)
    }
  }
  return opts
}

function runCmd(cmd, args, cwd, extraEnv = {}) {
  const res = spawnSync(cmd, args, {
    cwd,
    env: { ...process.env, ...extraEnv },
    encoding: 'utf8',
    windowsHide: true,
  })
  if (res.error) throw new Error(`执行 ${cmd} 失败: ${res.error.message}`)
  if (res.status !== 0) {
    throw new Error(`${cmd} ${args.join(' ')} 失败 (exit=${res.status}):\n${res.stdout || ''}\n${res.stderr || ''}`)
  }
  return String(res.stdout || '')
}

function sha256File(filePath) {
  const h = crypto.createHash('sha256')
  h.update(fs.readFileSync(filePath))
  return h.digest('hex')
}

function createZipFromDir(sourceDir, destZip) {
  if (process.platform === 'win32') {
    const psScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
if (Test-Path $env:ZIP_DST) { Remove-Item -Force $env:ZIP_DST }
[System.IO.Compression.ZipFile]::CreateFromDirectory($env:ZIP_SRC, $env:ZIP_DST, [System.IO.Compression.CompressionLevel]::Optimal, $false)
`
    runCmd('pwsh', ['-NoProfile', '-Command', psScript], REPO_ROOT, {
      ZIP_SRC: sourceDir,
      ZIP_DST: destZip,
    })
    return
  }
  runCmd('zip', ['-r', destZip, '.'], sourceDir)
}

function listZipEntries(zipPath) {
  if (process.platform === 'win32') {
    const psScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$z = [System.IO.Compression.ZipFile]::OpenRead($env:ZIP_DST)
try { $z.Entries | ForEach-Object { $_.FullName } } finally { $z.Dispose() }
`
    return runCmd('pwsh', ['-NoProfile', '-Command', psScript], REPO_ROOT, { ZIP_DST: zipPath })
      .split(/\r?\n/)
      .map((s) => s.trim().replace(/\\/g, '/'))
      .filter(Boolean)
  }
  return runCmd('unzip', ['-Z1', zipPath], REPO_ROOT)
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean)
}

function main() {
  const opts = parseArgs(process.argv.slice(2))
  const manifestPath = path.join(REPO_ROOT, 'plugins', opts.id, 'plugin.json')
  assert.ok(fs.existsSync(manifestPath), `插件清单不存在: ${manifestPath}`)
  const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'))

  assert.equal(manifest.id, opts.id, `plugin.json id (${manifest.id}) 与 --id (${opts.id}) 不一致`)
  assert.ok(SEMVER_STRICT.test(String(manifest.version || '')), `正式发布仅允许三段式 SemVer（x.y.z），当前为: ${manifest.version}`)
  assert.ok(Number(manifest.protocol_version) >= 1, 'plugin.json 必须声明 protocol_version >= 1')
  assert.ok(String(manifest.executable || '').trim().length > 0, 'plugin.json 缺少 executable')

  const cmdPkg = `./cmd/${opts.id}-plugin`
  assert.ok(fs.existsSync(path.join(REPO_ROOT, 'cmd', `${opts.id}-plugin`, 'main.go')), `插件入口包不存在: ${cmdPkg}`)

  const tmpBase = opts.outDir || fs.mkdtempSync(path.join(os.tmpdir(), `cp-plugin-${opts.id}-`))
  const pkgDir = path.join(tmpBase, 'pkg')
  fs.mkdirSync(pkgDir, { recursive: true })
  const shouldClean = !opts.outDir

  try {
    console.log(`[release-plugin] id=${opts.id} version=${manifest.version} target=${opts.target} stage=${tmpBase}`)

    const binPath = path.join(pkgDir, manifest.executable)
    runCmd('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', binPath, cmdPkg], REPO_ROOT, {
      GOOS: 'windows',
      GOARCH: 'amd64',
    })

    // 复制白名单资产：plugin.json 与可选 workflows/
    fs.copyFileSync(manifestPath, path.join(pkgDir, 'plugin.json'))
    const wfSub = String(manifest.workflows_subdir || '').trim()
    if (wfSub) {
      const wfSrc = path.join(REPO_ROOT, wfSub)
      if (fs.existsSync(wfSrc)) {
        const wfDst = path.join(pkgDir, wfSub)
        fs.mkdirSync(wfDst, { recursive: true })
        for (const f of fs.readdirSync(wfSrc)) {
          if (f.endsWith('.json')) {
            fs.copyFileSync(path.join(wfSrc, f), path.join(wfDst, f))
          }
        }
      }
    }

    // 离线自检 1：可执行体 --version 与 --manifest 实机探测
    const stat = fs.statSync(binPath)
    assert.ok(stat.size > 100_000, `插件可执行文件体积异常: ${stat.size}`)
    const verOut = runCmd(binPath, ['--version'], pkgDir).trim()
    assert.equal(verOut, `${opts.id} ${manifest.version}`, `--version 探测不匹配: got="${verOut}"`)
    const manOut = JSON.parse(runCmd(binPath, ['--manifest'], pkgDir))
    assert.equal(manOut.version, manifest.version, `--manifest 版本与 plugin.json 不一致`)
    assert.ok(String(manOut.name || '').trim().length > 0, '--manifest 缺少 name')
    console.log(`[offline-check] PASS binary probe (${stat.size} B, version="${verOut}", name="${manOut.name}")`)

    // 离线自检 2：打压缩包并核验包内白名单条目（禁含私有/运行目录）
    const zipName = `${opts.id}-v${manifest.version}-${opts.platform}.zip`
    const zipPath = path.join(tmpBase, zipName)
    createZipFromDir(pkgDir, zipPath)

    const entries = listZipEntries(zipPath)
    assert.ok(entries.includes('plugin.json'), '压缩包缺少 plugin.json')
    assert.ok(entries.includes(manifest.executable), `压缩包缺少入口可执行文件 ${manifest.executable}`)
    for (const e of entries) {
      const top = e.split('/')[0].toLowerCase()
      assert.ok(!FORBIDDEN_SEGMENTS.has(top), `压缩包包含禁止携带的保留目录: ${e}`)
    }
    const zipStat = fs.statSync(zipPath)
    const zipHash = sha256File(zipPath)
    console.log(`[offline-check] PASS zip package (${zipName}, ${zipStat.size} B, sha256=${zipHash.slice(0, 12)}..., entries=${entries.length})`)

    const sumsPath = path.join(tmpBase, 'SHA256SUMS.txt')
    fs.writeFileSync(sumsPath, `${zipHash}  ${zipName}\n`, 'utf8')

    // 3. 构造 eucli-release 静态索引条目模板
    const entryTemplate = {
      id: '{{id}}',
      name: manifest.name || manOut.name,
      description: manifest.description || manOut.description || '',
      version: '{{version}}',
      tag: '{{tag}}',
      protocolVersion: Number(manifest.protocol_version),
      tags: Array.isArray(manifest.tags) ? manifest.tags : [],
      releaseUrl: '{{releaseUrl}}',
      updatedAt: '{{generatedAt}}',
      platforms: {
        [opts.platform]: {
          fileName: '{{assets[0].fileName}}',
          url: '{{assets[0].downloadUrl}}',
          sha256: '{{assets[0].sha256}}',
          sizeBytes: '{{assets[0].sizeBytes}}',
          executable: manifest.executable,
        },
      },
      assets: '{{assets}}',
    }
    const entryPath = path.join(tmpBase, 'entry.template.json')
    fs.writeFileSync(entryPath, JSON.stringify(entryTemplate, null, 2) + '\n', 'utf8')

    if (opts.offlineOnly) {
      console.log('[release-plugin] --offline-only completed cleanly.')
      return
    }

    // 4. 转调 eucli-release 事务引擎（先预检 catalog.json -> 先传 Release 资产 -> 后更新本仓 catalog.json）
    const relArgs = [
      '--target',
      opts.target,
      'publish',
      '--id',
      opts.id,
      '--version',
      manifest.version,
      '--name',
      `${manifest.name || opts.id} v${manifest.version}`,
      '--description',
      manifest.description || `Compute Pilot scenario plugin ${opts.id} v${manifest.version}`,
      '--asset',
      zipPath,
      '--asset',
      sumsPath,
      '--entry',
      entryPath,
      '--json',
    ]
    if (opts.dryRun) relArgs.push('--dry-run')
    if (opts.force) relArgs.push('--force')

    console.log(`[release-plugin] invoking eucli-release (${opts.dryRun ? 'dry-run' : 'live'})...`)
    const out = runCmd('eucli-release', relArgs, REPO_ROOT)
    console.log(out.trim())
  } finally {
    if (shouldClean) {
      fs.rmSync(tmpBase, { recursive: true, force: true })
    }
  }
}

main()
