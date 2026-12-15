import test from 'node:test'
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { REPO_ROOT, assertRepoRoot, buildScanArgs, parseArgs, resolveGitleaksBin } from './run.mjs'

test('parseArgs 与 buildScanArgs 契约', () => {
  assert.deepEqual(parseArgs([]), { help: false, root: '', gitleaksBin: '', mode: 'all' })
  assert.throws(() => parseArgs(['--mode', 'bad']), /未知扫描模式/u)
  const ctx = { configPath: 'r/.gitleaks.toml', root: 'r' }
  assert.deepEqual(buildScanArgs('dir', ctx), ['dir', '--config', 'r/.gitleaks.toml', '--no-banner', '--redact', 'r'])
  assert.deepEqual(buildScanArgs('staged', ctx), ['git', '--config', 'r/.gitleaks.toml', '--no-banner', '--redact', '--staged', 'r'])
  assert.deepEqual(buildScanArgs('git', ctx), ['git', '--config', 'r/.gitleaks.toml', '--no-banner', '--redact', '--log-opts=--all', 'r'])
  assert.doesNotThrow(() => assertRepoRoot(REPO_ROOT))
})

test('负向反证：真实 gitleaks 必须拦下合成陷阱凭据且 --redact 不泄露明文', () => {
  // 高置信度合成凭据只在运行期拼接，绝不以连续字面量落盘源码
  const trapCredential = ['ghp', '_', 'Z9y8X7w6V5u4T3s2R1q0P9o8N7m6L5k4J3h2'].join('')
  const trapDir = fs.mkdtempSync(path.join(os.tmpdir(), 'cp-plugins-secret-trap-'))
  try {
    fs.writeFileSync(path.join(trapDir, 'trap.txt'), `token = "${trapCredential}"\n`)
    const { bin } = resolveGitleaksBin()
    const result = spawnSync(bin, buildScanArgs('dir', {
      configPath: path.join(REPO_ROOT, '.gitleaks.toml'),
      root: trapDir,
    }), { cwd: REPO_ROOT, encoding: 'utf8', windowsHide: true })

    assert.equal(result.error, undefined, `gitleaks 无法执行：${result.error?.message || ''}`)
    assert.notEqual(result.status, 0, '真实 gitleaks 未拦下合成陷阱凭据')
    const output = `${result.stdout || ''}\n${result.stderr || ''}`
    assert.ok(!output.includes(trapCredential), 'gitleaks 输出泄露了陷阱凭据明文（--redact 未生效）')
  } finally {
    fs.rmSync(trapDir, { recursive: true, force: true })
  }
})
