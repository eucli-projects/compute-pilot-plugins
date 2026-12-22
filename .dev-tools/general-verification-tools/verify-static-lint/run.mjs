#!/usr/bin/env node
// verify-static-lint：compute-pilot-plugins 双语言（Go + Python）广义静态检查原子。
// 对齐 HYP 20261210104925071 / 20261210184440988：
//   1. golangci-lint config verify & run（仓根 .golangci.yml v2 通用基线）
//   2. ruff check（modules/ 下嵌入的远端 Python 脚本：E,F,B,BLE,SIM）
//   3. python -m py_compile（语法字节码编译验证，使用临时 PYTHONPYCACHEPREFIX 零污染工作树）

import { spawnSync } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import process from 'node:process'
import { fileURLToPath } from 'node:url'

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url))
const REPO_ROOT = path.resolve(SCRIPT_DIR, '..', '..', '..')
const IS_WINDOWS = process.platform === 'win32'

function log(message) {
  process.stdout.write(`[verify-static-lint] ${message}\n`)
}

function resolveBin(name, envKey, fallbackCandidates = []) {
  const fromEnv = String(process.env[envKey] || '').trim()
  if (fromEnv && fs.existsSync(fromEnv)) return fromEnv
  const names = IS_WINDOWS ? [`${name}.exe`, `${name}.cmd`, name] : [name]
  const pathDirs = String(process.env.PATH || process.env.Path || '').split(IS_WINDOWS ? ';' : ':')
  for (const dir of pathDirs) {
    if (!dir) continue
    for (const n of names) {
      const cand = path.join(dir, n)
      if (fs.existsSync(cand)) return cand
    }
  }
  for (const cand of fallbackCandidates) {
    if (cand && fs.existsSync(cand)) return cand
  }
  throw new Error(`未找到可执行程序 ${name}（请配置 ${envKey} 或将其加入 PATH）`)
}

function runStep(label, cmd, args, { cwd = REPO_ROOT, env = process.env } = {}) {
  const startedAt = Date.now()
  log(`执行「${label}」：${path.basename(cmd)} ${args.join(' ')}`)
  const res = spawnSync(cmd, args, {
    cwd,
    env,
    stdio: 'inherit',
    windowsHide: true,
  })
  if (res.error) throw new Error(`「${label}」启动失败：${res.error.message}`)
  if (res.status !== 0) throw new Error(`「${label}」失败（退出码 ${res.status ?? 'null'}）`)
  log(`通过「${label}」（耗时 ${Date.now() - startedAt}ms）`)
}

function collectPythonFiles(dir) {
  const out = []
  if (!fs.existsSync(dir)) return out
  const stack = [dir]
  while (stack.length > 0) {
    const cur = stack.pop()
    for (const ent of fs.readdirSync(cur, { withFileTypes: true })) {
      if (ent.name === '__pycache__' || ent.name.startsWith('.')) continue
      const full = path.join(cur, ent.name)
      if (ent.isDirectory()) stack.push(full)
      else if (ent.isFile() && ent.name.endsWith('.py')) out.push(full)
    }
  }
  return out.sort()
}

function main() {
  const startedAt = Date.now()
  const golangciBin = resolveBin('golangci-lint', 'GOLANGCI_LINT_BIN', [
    'E:\\dev\\tools\\golangci-lint\\golangci-lint.exe',
  ])
  const ruffBin = resolveBin('ruff', 'RUFF_BIN', [
    'E:\\dev\\tools\\uv\\bin\\ruff.exe',
  ])
  const pythonBin = IS_WINDOWS
    ? resolveBin('python', 'PYTHON_BIN', [])
    : (() => {
        try {
          return resolveBin('python3', 'PYTHON_BIN', ['/usr/bin/python3'])
        } catch {
          return resolveBin('python', 'PYTHON_BIN', [])
        }
      })()

  process.stdout.write('\n===== [1/3] Go 广义静态检查（golangci-lint v2） =====\n')
  runStep('golangci-lint config verify', golangciBin, ['config', 'verify', '--config', '.golangci.yml'])
  runStep('golangci-lint run', golangciBin, [
    'run',
    '--config', '.golangci.yml',
    '--max-issues-per-linter=0',
    '--max-same-issues=0',
    './...',
  ])
  runStep('golangci-lint run (.dev-tools)', golangciBin, [
    'run',
    '--config', path.join('..', '.golangci.yml'),
    '--max-issues-per-linter=0',
    '--max-same-issues=0',
    './...',
  ], { cwd: path.join(REPO_ROOT, '.dev-tools') })

  process.stdout.write('\n===== [2/3] Python 嵌入脚本广义 Lint（ruff） =====\n')
  runStep('ruff check', ruffBin, [
    'check',
    '--select', 'E,F,B,BLE,SIM',
    '--ignore', 'E501,BLE001',
    'modules/',
  ])

  process.stdout.write('\n===== [3/3] Python 嵌入脚本语法编译校验（py_compile） =====\n')
  const pyFiles = collectPythonFiles(path.join(REPO_ROOT, 'modules'))
  if (pyFiles.length === 0) {
    throw new Error('modules/ 下未发现任何 Python 脚本资产')
  }
  const pycacheTmp = fs.mkdtempSync(path.join(os.tmpdir(), 'cp-plugins-pycache-'))
  try {
    runStep(`python -m py_compile (${pyFiles.length} files)`, pythonBin, ['-m', 'py_compile', ...pyFiles], {
      env: { ...process.env, PYTHONPYCACHEPREFIX: pycacheTmp },
    })
  } finally {
    fs.rmSync(pycacheTmp, { recursive: true, force: true })
  }

  log(`PASS：3/3 项双语言静态检查全部通过（总耗时 ${Date.now() - startedAt}ms）`)
}

try {
  main()
} catch (error) {
  process.stderr.write(`[verify-static-lint] 错误：${error?.message || error}\n`)
  process.exitCode = 1
}
