#!/usr/bin/env node
// verify-secret-scan：compute-pilot-plugins 静态密钥扫描原子（对齐 HYP 20261211081248058）。
// 以仓根 .gitleaks.toml 为唯一配置，依次扫描 dir / staged / git（--redact 脱敏）。

import { spawnSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'
import { fileURLToPath, pathToFileURL } from 'node:url'

const SCRIPT_PATH = fileURLToPath(import.meta.url)
const SCRIPT_DIR = path.dirname(SCRIPT_PATH)
export const REPO_ROOT = path.resolve(SCRIPT_DIR, '..', '..', '..')
export const SCAN_MODES = ['all', 'dir', 'staged', 'git']
const SCAN_STEP_MODES = ['dir', 'staged', 'git']
const CONFIG_FILE_NAME = '.gitleaks.toml'
const ROOT_SENTINEL_FILE = 'go.mod'
const IS_WINDOWS = process.platform === 'win32'

const STEP_LABELS = {
  dir: '工作树文件扫描（gitleaks dir）',
  staged: '暂存区变更扫描（gitleaks git --staged）',
  git: '全量历史扫描（gitleaks git --log-opts=--all）',
}

class ToolError extends Error {
  constructor(message) {
    super(message)
    this.name = 'ToolError'
  }
}

function log(message) {
  process.stdout.write(`[verify-secret-scan] ${message}\n`)
}

function errorText(error) {
  return String(error?.message || error || '未知错误')
}

function defaultFileExists(filePath) {
  try {
    return fs.statSync(filePath).isFile()
  } catch {
    return false
  }
}

export function parseArgs(argv) {
  const options = { help: false, root: '', gitleaksBin: '', mode: 'all' }
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]
    if (arg === '-h' || arg === '--help') {
      options.help = true
      continue
    }
    if (arg === '--root' || arg === '--gitleaks-bin' || arg === '--mode') {
      const val = argv[i + 1]
      if (val === undefined || val.startsWith('--')) throw new ToolError(`参数 ${arg} 缺少取值`)
      i += 1
      if (arg === '--root') options.root = val
      else if (arg === '--gitleaks-bin') options.gitleaksBin = val
      else {
        if (!SCAN_MODES.includes(val)) throw new ToolError(`未知扫描模式：${val}（可选：${SCAN_MODES.join('、')}）`)
        options.mode = val
      }
      continue
    }
    throw new ToolError(`未知参数：${arg}`)
  }
  return options
}

export function resolveGitleaksBin({ cliValue = '', env = process.env, platform = process.platform, fileExists = defaultFileExists } = {}) {
  const explicit = String(cliValue || '').trim()
  if (explicit) return { bin: explicit, source: 'cli' }
  const envVal = String(env.GITLEAKS_BIN || '').trim()
  if (envVal) return { bin: envVal, source: 'env' }
  const pathApi = platform === 'win32' ? path.win32 : path.posix
  const delim = platform === 'win32' ? ';' : ':'
  const names = platform === 'win32' ? ['gitleaks.exe', 'gitleaks.cmd', 'gitleaks'] : ['gitleaks']
  for (const dir of String(env.PATH || env.Path || env.path || '').split(delim)) {
    if (!dir) continue
    for (const name of names) {
      const cand = pathApi.join(dir, name)
      if (fileExists(cand)) return { bin: cand, source: 'path' }
    }
  }
  throw new ToolError('无法定位 gitleaks：请传 --gitleaks-bin、设 GITLEAKS_BIN 或加入 PATH')
}

export function assertRepoRoot(root) {
  let st = null
  try { st = fs.statSync(root) } catch { st = null }
  if (!st || !st.isDirectory()) throw new ToolError(`仓库根不存在或不是目录：${root}`)
  const missing = [ROOT_SENTINEL_FILE, CONFIG_FILE_NAME].filter((f) => !fs.existsSync(path.join(root, f)))
  if (missing.length > 0) throw new ToolError(`仓库根缺少必需文件（${missing.join('、')}）：${root}`)
}

export function buildScanArgs(mode, { configPath, root }) {
  const common = ['--config', configPath, '--no-banner', '--redact']
  if (mode === 'dir') return ['dir', ...common, root]
  if (mode === 'staged') return ['git', ...common, '--staged', root]
  if (mode === 'git') return ['git', ...common, '--log-opts=--all', root]
  throw new ToolError(`未知扫描模式：${mode}`)
}

function main(argv = process.argv.slice(2)) {
  const startedAt = Date.now()
  const opts = parseArgs(argv)
  if (opts.help) {
    process.stdout.write('用法：node .dev-tools/general-verification-tools/verify-secret-scan/run.mjs [--mode all|dir|staged|git] [--root <dir>] [--gitleaks-bin <path>]\n')
    return 0
  }
  const root = opts.root ? path.resolve(opts.root) : REPO_ROOT
  assertRepoRoot(root)
  const resolved = resolveGitleaksBin({ cliValue: opts.gitleaksBin })
  const ctx = { bin: resolved.bin, configPath: path.join(root, CONFIG_FILE_NAME), root }
  const steps = opts.mode === 'all' ? SCAN_STEP_MODES : [opts.mode]

  for (let i = 0; i < steps.length; i += 1) {
    const mode = steps[i]
    const args = buildScanArgs(mode, ctx)
    log(`[${i + 1}/${steps.length}] ${STEP_LABELS[mode]}`)
    const res = spawnSync(ctx.bin, args, { cwd: ctx.root, stdio: 'inherit', windowsHide: true, env: process.env })
    if (res.error) throw new ToolError(`执行 gitleaks 失败：${errorText(res.error)}`)
    if (res.status !== 0) throw new ToolError(`${STEP_LABELS[mode]} 失败（退出码 ${res.status ?? 'null'}）`)
  }
  log(`PASS：${steps.length}/${steps.length} 项静态密钥扫描全部通过（总耗时 ${Date.now() - startedAt}ms）`)
  return 0
}

const invokedUrl = process.argv[1] ? pathToFileURL(path.resolve(process.argv[1])).href : ''
const isMain = IS_WINDOWS ? invokedUrl.toLowerCase() === import.meta.url.toLowerCase() : invokedUrl === import.meta.url
if (isMain) {
  try {
    process.exitCode = main()
  } catch (error) {
    process.stderr.write(`[verify-secret-scan] 错误：${errorText(error)}\n`)
    process.exitCode = 1
  }
}
