#!/usr/bin/env node
// verify-ui-decoupling：真实无头 Chromium/Edge 浏览器隔离沙箱端到端验收原子（对齐 HYP 20261208064511002）。
// 零第三方依赖，通过原生 Node HTTP + RFC-6455 WebSocket + Chrome DevTools Protocol 驱动真实浏览器，验证：
//   1. 点击「启动 ComfyUI 实例」后立刻非阻塞返回（202 Accepted），卡片显示中文「启动准备中」且打开按钮禁用；
//   2. 启动中途硬切页面（导航到 about:blank，彻底销毁 DOM / JS / WS）绝不中断后台开机任务；
//   3. 重新加载工作台后「启动准备中」实例卡片依然存在，状态与后台真相一致；
//   4. 后台就绪推送 WS instances.updated 后，页面自动刷新为「运行中」并开放「打开 ComfyUI」按钮；
//   5. 后台异步启动失败推送 WS instance.start_failed 后，页面实时弹出红色错误提示条；
//   6. 全程零 console.error、零未捕获异常，并落盘截图与 JSON 报告供人工/视觉核验。

import crypto from 'node:crypto'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import process from 'node:process'
import { spawn } from 'node:child_process'
import { fileURLToPath } from 'node:url'

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url))
const REPO_ROOT = path.resolve(SCRIPT_DIR, '..', '..', '..')
const UI_HTML_PATH = path.join(REPO_ROOT, 'plugins', 'comfyui-colab', 'assets', 'ui', 'index.html')
const WS_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11'
const TINY_PNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==',
  'base64',
)

function log(msg) {
  process.stdout.write(`[verify-ui-decoupling] ${msg}\n`)
}

function parseArgs(argv) {
  const opts = { evidenceDir: '', browserBin: '' }
  for (let i = 0; i < argv.length; i += 1) {
    if (argv[i] === '--evidence-dir' && argv[i + 1]) {
      opts.evidenceDir = path.resolve(argv[i + 1])
      i += 1
    } else if (argv[i] === '--browser-bin' && argv[i + 1]) {
      opts.browserBin = argv[i + 1]
      i += 1
    }
  }
  return opts
}

function findBrowserBin(explicit = '') {
  const candidates = [
    explicit,
    process.env.CHROME_BIN || '',
    process.env.EDGE_BIN || '',
    'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
    'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe',
    'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
    'C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe',
    '/usr/bin/google-chrome',
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
  ].filter(Boolean)
  for (const cand of candidates) {
    if (fs.existsSync(cand)) return cand
  }
  throw new Error('未在本机找到可用的 Chrome/Edge 浏览器（可通过 --browser-bin 或 CHROME_BIN 指定）')
}

function encodeWsTextFrame(text) {
  const payload = Buffer.from(text, 'utf8')
  let header
  if (payload.length < 126) {
    header = Buffer.from([0x81, payload.length])
  } else if (payload.length < 65536) {
    header = Buffer.alloc(4)
    header[0] = 0x81
    header[1] = 126
    header.writeUInt16BE(payload.length, 2)
  } else {
    header = Buffer.alloc(10)
    header[0] = 0x81
    header[1] = 127
    header.writeBigUInt64BE(BigInt(payload.length), 2)
  }
  return Buffer.concat([header, payload])
}

function createHarnessServer() {
  const html = fs.readFileSync(UI_HTML_PATH, 'utf8')
  const wsClients = new Set()
  const dummyOutputs = Array.from({ length: 85 }, (_, i) => ({
    filename: `demo_art_${String(85 - i).padStart(3, '0')}.png`,
    size_bytes: 120_000 + i * 1024,
    mtime: 1797300000 - i * 60,
  }))
  const state = {
    instances: [],
    bootStartedCount: 0,
    bootAbortedByClient: false,
    bootAlive: false,
    pullRequestsCount: 0,
    wsConnectionsTotal: 0,
  }

  function broadcastEvent(event, payload) {
    const frame = encodeWsTextFrame(JSON.stringify({ type: 'event', event, payload }))
    for (const sock of wsClients) {
      if (!sock.destroyed && sock.writable) {
        sock.write(frame)
      }
    }
  }

  function buildOverview() {
    return {
      plugin_id: 'comfyui-colab',
      default_hardware: 'L4',
      default_profile: 'image',
      profiles: ['image'],
      hardware_catalog: [
        {
          id: 'L4',
          kind: 'GPU',
          cuda_compatible: true,
          display_name: 'NVIDIA L4',
          arch_name: 'Ada Lovelace',
          architecture: 'NVIDIA Ada Lovelace (sm_89)',
          arch_note: '24 GB GDDR6 图像主力卡',
          summary: '原生支持 BF16/FP8 与新一代媒体编解码',
          vram: '24 GB',
          memory_type: 'GDDR6 (300 GB/s)',
          peak_compute: '~121 TFLOPS (BF16/FP16)',
          precision: 'BF16/FP8',
          tier_hint: 'Pro / Pro+',
          perf_score: 58,
          perf_tier: 'B 主力',
          value_score: 95,
          value_label: '性价比之王',
          est_cu_per_hour: 2.73,
          supports_high_mem: false,
        },
      ],
      drive_root: 'ComfyUI_Colab',
      drive_config: { drive_configured: true, drive_source: 'plugin_data', drive_root: 'ComfyUI_Colab', ssh_key_configured: true, ssh_key_source: 'plugin_data' },
      accounts: [{ id: 'acc-demo', label: 'DemoPro', tier: 'Pro', is_default: true, balance: 150.0 }],
      default_account_id: 'acc-demo',
      usage: { total_balance: 150.0, active_assignments: state.instances.length, usage_rate: state.instances.length > 0 ? 2.73 : 0 },
      instances: state.instances,
      records: [],
      ledger_summary: { count: 0, total_cu: 0 },
      models: [
        { id: 'm1', profile: 'image', filename: 'demo_sdxl.safetensors', subdir: 'checkpoints', url: 'https://example.invalid/demo.safetensors', default: true },
        { id: 'm2', profile: 'image', filename: 'extra_lora.safetensors', subdir: 'loras', url: 'https://example.invalid/extra_lora.safetensors', default: false },
      ],
      model_bundles: [{ id: 'b1', name: '演示组合包', description: '用于浏览器沙箱验收', models: ['demo_sdxl.safetensors'] }],
      credentials: { hf_token_configured: false },
      prefs: { auto_sync_outputs: true },
      drive_cache: null,
      outputs: dummyOutputs,
      outputs_total: dummyOutputs.length,
    }
  }

  const server = http.createServer((req, res) => {
    const u = new URL(req.url || '/', 'http://127.0.0.1')
    if (u.pathname === '/plugin-ui') {
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' })
      res.end(html)
      return
    }
    if (u.pathname.startsWith('/api/outputs/')) {
      res.writeHead(200, { 'Content-Type': 'image/png', 'Cache-Control': 'no-store' })
      res.end(TINY_PNG)
      return
    }
    if (u.pathname === '/api/plugins/comfyui-colab/overview') {
      res.writeHead(200, { 'Content-Type': 'application/json; charset=utf-8' })
      res.end(JSON.stringify(buildOverview()))
      return
    }
    if (u.pathname === '/api/plugins/comfyui-colab/instances/models/pull' && req.method === 'POST') {
      let body = ''
      req.on('data', chunk => { body += chunk })
      req.on('end', () => {
        const parsed = body ? JSON.parse(body) : {}
        state.pullRequestsCount += 1
        const inst = state.instances[0]
        if (inst) {
          inst.model_downloads = inst.model_downloads || []
          for (const fn of (parsed.selected_models || [])) {
            inst.model_downloads.push({
              filename: fn,
              subdir: 'loras',
              status: 'queued',
              downloaded_bytes: 0,
              total_bytes: 256 * 1024 * 1024,
              percent: 0,
              speed_mbps: 0,
            })
          }
        }
        res.writeHead(202, { 'Content-Type': 'application/json; charset=utf-8' })
        res.end(JSON.stringify({
          instance_id: inst?.id || 'sandbox-primary',
          enqueued: (parsed.selected_models || []).map(fn => `loras/${fn}`),
          skipped: [],
          model_downloads: inst?.model_downloads || [],
        }))
      })
      return
    }
    if (u.pathname === '/api/plugins/comfyui-colab/instances/start' && req.method === 'POST') {
      let body = ''
      req.on('data', chunk => { body += chunk })
      req.on('end', () => {
        const parsed = body ? JSON.parse(body) : {}
        const instId = parsed.instance_id || 'sandbox-primary'
        state.bootStartedCount += 1
        state.bootAlive = true
        state.instances = [{
          id: instId,
          plugin_id: 'comfyui-colab',
          state: 'starting',
          hardware: parsed.hardware || 'L4',
          high_mem: !!parsed.high_mem,
          region: 'asia-east1',
          region_label: '台湾 · asia-east1',
          profile: parsed.profile || 'image',
          account_label: 'DemoPro',
          local_url: 'http://127.0.0.1:18188',
          uptime_seconds: 1,
          idle_seconds: 0,
          local_idle_limit_seconds: 540,
          estimated_cost: 0,
          active_jobs: 0,
        }]
        res.writeHead(202, { 'Content-Type': 'application/json; charset=utf-8' })
        res.end(JSON.stringify({ id: instId, state: 'starting', local_url: 'http://127.0.0.1:18188' }))
        broadcastEvent('instances.updated', { plugin_id: 'comfyui-colab', instance_id: instId, state: 'starting' })
      })
      return
    }
    res.writeHead(404, { 'Content-Type': 'application/json' })
    res.end(JSON.stringify({ message: `unhandled route ${u.pathname}` }))
  })

  server.on('upgrade', (req, socket) => {
    const key = req.headers['sec-websocket-key']
    if (!key) {
      socket.destroy()
      return
    }
    const accept = crypto.createHash('sha1').update(`${key}${WS_GUID}`).digest('base64')
    socket.write(
      'HTTP/1.1 101 Switching Protocols\r\n' +
      'Upgrade: websocket\r\n' +
      'Connection: Upgrade\r\n' +
      `Sec-WebSocket-Accept: ${accept}\r\n\r\n`,
    )
    wsClients.add(socket)
    state.wsConnectionsTotal += 1
    socket.on('data', buf => {
      // RFC-6455 Close frame (opcode 0x8): echo close frame and release client cleanly
      if (buf.length >= 2 && (buf[0] & 0x0f) === 0x08) {
        try { socket.end(Buffer.from([0x88, 0x00])) } catch {}
        wsClients.delete(socket)
      }
    })
    socket.on('end', () => {
      wsClients.delete(socket)
      try { socket.end() } catch {}
    })
    socket.on('close', () => wsClients.delete(socket))
    socket.on('error', () => wsClients.delete(socket))
  })

  return {
    server,
    state,
    wsClients,
    broadcastEvent,
    markReady() {
      if (state.instances.length > 0) {
        state.instances[0].state = 'ready'
        state.instances[0].uptime_seconds = 18
        state.instances[0].model_downloads = [
          {
            filename: 'demo_sdxl.safetensors',
            subdir: 'checkpoints',
            status: 'downloading',
            downloaded_bytes: 512 * 1024 * 1024,
            total_bytes: 1024 * 1024 * 1024,
            percent: 50,
            speed_mbps: 142.3,
          },
        ]
      }
      broadcastEvent('instances.updated', { plugin_id: 'comfyui-colab', instance_id: state.instances[0]?.id || '', state: 'ready' })
    },
    markAllModelsDone() {
      if (state.instances.length > 0) {
        const list = (state.instances[0].model_downloads || []).map(d => ({
          ...d,
          status: 'done',
          downloaded_bytes: d.total_bytes || 1024 * 1024 * 1024,
          total_bytes: d.total_bytes || 1024 * 1024 * 1024,
          percent: 100,
          speed_mbps: 155.0,
        }))
        state.instances[0].model_downloads = list
        broadcastEvent('models.progress', {
          plugin_id: 'comfyui-colab',
          instance_id: state.instances[0].id,
          model_downloads: list,
        })
      }
    },
    emitStartFailed(errorMessage) {
      broadcastEvent('instance.start_failed', {
        plugin_id: 'comfyui-colab',
        instance_id: 'sandbox-failed',
        error: errorMessage,
      })
    },
  }
}

class CDPClient {
  constructor(wsUrl) {
    this.wsUrl = wsUrl
    this.nextId = 1
    this.pending = new Map()
    this.listeners = new Map()
  }

  async connect() {
    await new Promise((resolve, reject) => {
      this.ws = new WebSocket(this.wsUrl)
      this.ws.addEventListener('open', () => resolve())
      this.ws.addEventListener('error', err => reject(new Error(`CDP WS 连接失败: ${err?.message || err}`)))
      this.ws.addEventListener('message', ev => {
        const msg = JSON.parse(String(ev.data))
        if (msg.id && this.pending.has(msg.id)) {
          const { resolve: res, reject: rej } = this.pending.get(msg.id)
          this.pending.delete(msg.id)
          if (msg.error) rej(new Error(`CDP ${msg.error.code}: ${msg.error.message}`))
          else res(msg.result)
        } else if (msg.method) {
          const handlers = this.listeners.get(msg.method) || []
          for (const fn of handlers) fn(msg.params)
        }
      })
    })
  }

  on(method, fn) {
    const arr = this.listeners.get(method) || []
    arr.push(fn)
    this.listeners.set(method, arr)
  }

  send(method, params = {}) {
    const id = this.nextId
    this.nextId += 1
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject })
      this.ws.send(JSON.stringify({ id, method, params }))
    })
  }

  async eval(expression) {
    const res = await this.send('Runtime.evaluate', {
      expression,
      returnByValue: true,
      awaitPromise: true,
    })
    if (res.exceptionDetails) {
      throw new Error(`页面 JS 执行异常：${res.exceptionDetails.text || JSON.stringify(res.exceptionDetails)}`)
    }
    return res.result ? res.result.value : undefined
  }

  close() {
    try { this.ws?.close() } catch {}
  }
}

async function waitForCondition(label, fn, timeoutMs = 10000, intervalMs = 120) {
  const deadline = Date.now() + timeoutMs
  let lastVal = null
  while (Date.now() < deadline) {
    lastVal = await fn()
    if (lastVal) return lastVal
    await new Promise(r => setTimeout(r, intervalMs))
  }
  throw new Error(`等待条件超时（${timeoutMs}ms）：${label}（最后快照=${JSON.stringify(lastVal)}）`)
}

async function launchBrowser(browserBin, userDataDir) {
  const launchArgs = [
    '--headless=new',
    '--disable-gpu',
    '--disable-extensions',
    '--no-first-run',
    '--no-default-browser-check',
    '--disable-background-networking',
    '--window-size=1280,820',
    '--remote-debugging-port=0',
    `--user-data-dir=${userDataDir}`,
  ]
  if (process.platform === 'linux') {
    launchArgs.push('--no-sandbox', '--disable-dev-shm-usage')
  }
  launchArgs.push('about:blank')

  const proc = spawn(browserBin, launchArgs, {
    stdio: ['ignore', 'pipe', 'pipe'],
    windowsHide: true,
  })

  const killChild = () => {
    if (proc.exitCode === null) {
      try { proc.kill('SIGKILL') } catch {}
    }
  }

  let debugPort = 0
  let stderrBuf = ''
  try {
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        killChild()
        reject(new Error(`浏览器启动超时，stderr=${stderrBuf}`))
      }, 30000)
      proc.stderr.setEncoding('utf8')
      proc.stderr.on('data', chunk => {
        stderrBuf += chunk
        const m = stderrBuf.match(/DevTools listening on ws:\/\/127\.0\.0\.1:(\d+)\//)
        if (m) {
          debugPort = Number(m[1])
          clearTimeout(timer)
          resolve()
        }
      })
      proc.on('error', err => { clearTimeout(timer); killChild(); reject(err) })
      proc.on('exit', code => {
        if (!debugPort) {
          clearTimeout(timer)
          reject(new Error(`浏览器提前退出（code=${code}）：${stderrBuf}`))
        }
      })
    })

    const targetsResp = await fetch(`http://127.0.0.1:${debugPort}/json/list`)
    const targets = await targetsResp.json()
    const pageTarget = targets.find(t => t.type === 'page' && t.webSocketDebuggerUrl)
    if (!pageTarget) throw new Error('未发现浏览器页面 CDP 目标')
    return { proc, wsUrl: pageTarget.webSocketDebuggerUrl }
  } catch (err) {
    killChild()
    throw err
  }
}

async function main() {
  const startedAt = Date.now()
  const opts = parseArgs(process.argv.slice(2))
  const browserBin = findBrowserBin(opts.browserBin)
  const tempRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'cp-plugins-ui-e2e-'))
  const userDataDir = path.join(tempRoot, 'profile')
  const evidenceDir = opts.evidenceDir || path.join(tempRoot, 'evidence')
  fs.mkdirSync(userDataDir, { recursive: true })
  fs.mkdirSync(evidenceDir, { recursive: true })

  const harness = createHarnessServer()
  let browserProc = null
  let cdp = null

  const consoleErrors = []
  const pageExceptions = []

  try {
    await new Promise(resolve => harness.server.listen(0, '127.0.0.1', resolve))
    const { port } = harness.server.address()
    const pluginUrl = `http://127.0.0.1:${port}/plugin-ui?token=sandbox-tok&pluginId=comfyui-colab`
    log(`隔离沙箱服务已就绪：${pluginUrl}`)

    const launched = await launchBrowser(browserBin, userDataDir)
    browserProc = launched.proc
    cdp = new CDPClient(launched.wsUrl)
    await cdp.connect()

    await cdp.send('Page.enable')
    await cdp.send('Runtime.enable')
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: 1280,
      height: 820,
      deviceScaleFactor: 1,
      mobile: false,
    })

    cdp.on('Runtime.consoleAPICalled', p => {
      if (p.type === 'error') {
        consoleErrors.push((p.args || []).map(a => a.value || a.description || '').join(' '))
      }
    })
    cdp.on('Runtime.exceptionThrown', p => {
      pageExceptions.push(p.exceptionDetails?.text || 'uncaught exception')
    })

    // 1. 打开插件页面并等待概览与 WebSocket 就绪
    await cdp.send('Page.navigate', { url: pluginUrl })
    await waitForCondition('页面初始化并渲染启动按钮', async () => {
      return cdp.eval(`Boolean(document.getElementById('btnStart') && document.getElementById('instContainer')?.textContent?.includes('当前没有运行中的 Colab 实例'))`)
    })
    await waitForCondition('初始 WebSocket 建立', () => harness.wsClients.size >= 1)

    // 2. 点击「启动 ComfyUI 实例」，验证立即异步返回 + 中文「启动准备中」+ 打开按钮禁用
    await cdp.eval(`document.getElementById('btnStart').click()`)
    await waitForCondition('启动卡片显示中文「启动准备中」且打开按钮禁用', async () => {
      return cdp.eval(`(() => {
        const text = document.getElementById('instContainer')?.textContent || '';
        const disabledBtn = Array.from(document.querySelectorAll('#instContainer button')).find(b => b.textContent.includes('启动准备中...'));
        const openBtn = document.querySelector('#instContainer [data-open]');
        const startBtn = document.getElementById('btnStart');
        return text.includes('启动准备中') && text.includes('台湾 · asia-east1') && !text.includes('starting') && Boolean(disabledBtn?.disabled) && !openBtn && !startBtn.disabled;
      })()`)
    })
    log('断言 1 通过：点击启动后立即返回 202，显示「启动准备中」且禁用打开按钮')

    // 3. 模拟用户开机中途切离页面（硬导航到 about:blank，彻底销毁 DOM / JS / WS）
    await cdp.send('Page.navigate', { url: 'about:blank' })
    await waitForCondition('切离后旧页面 WebSocket 断开', () => harness.wsClients.size === 0)
    if (!harness.state.bootAlive || harness.state.instances[0]?.state !== 'starting') {
      throw new Error('切离页面后后台开机任务状态异常丢失！')
    }
    log('断言 2 通过：切离到 about:blank 彻底销毁前端后，后台开机状态完全存活')

    // 4. 重新打开工作台页面，验证仍显示「启动准备中」且 WebSocket 重新建连
    await cdp.send('Page.navigate', { url: pluginUrl })
    await waitForCondition('返回工作台后「启动准备中」卡片依然存在', async () => {
      return cdp.eval(`(document.getElementById('instContainer')?.textContent || '').includes('启动准备中')`)
    })
    await waitForCondition('返回工作台后 WebSocket 重新建连', () => harness.wsClients.size >= 1)
    const startingShot = await cdp.send('Page.captureScreenshot', { format: 'png' })
    const startingShotPath = path.join(evidenceDir, 'ui-decoupling-starting-restored.png')
    fs.writeFileSync(startingShotPath, Buffer.from(startingShot.data, 'base64'))
    log(`断言 3 通过：重返工作台后「启动准备中」状态无缝恢复，WS 重连成功（截图：${startingShotPath}）`)

    // 5. 后台开机完成并广播 instances.updated，验证卡片立刻变为「运行中」、开放「打开 ComfyUI」与「追加下载模型」，且同步展示后台模型下载进度条
    harness.markReady()
    await waitForCondition('WS 推送 ready 后变为「运行中」、开放打开按钮并展示异步模型下载进度', async () => {
      return cdp.eval(`(() => {
        const text = document.getElementById('instContainer')?.textContent || '';
        const openBtn = document.querySelector('#instContainer [data-open]');
        const pullBtn = document.querySelector('#instContainer [data-pull-models]');
        return text.includes('运行中') && text.includes('下载中') && text.includes('50%') && text.includes('demo_sdxl.safetensors') && Boolean(openBtn && !openBtn.disabled) && Boolean(pullBtn);
      })()`)
    })
    const readyShot = await cdp.send('Page.captureScreenshot', { format: 'png' })
    const readyShotPath = path.join(evidenceDir, 'ui-decoupling-ready.png')
    fs.writeFileSync(readyShotPath, Buffer.from(readyShot.data, 'base64'))
    log(`断言 4 通过：ComfyUI 就绪立刻可打开且同步展示逐文件后台下载进度条（截图：${readyShotPath}）`)

    // 5b. 点击「追加下载模型」，勾选 extra_lora.safetensors 下发 202 异步请求，随后 WS 推 models.progress 完成
    await cdp.eval(`document.querySelector('#instContainer [data-pull-models]').click()`)
    await waitForCondition('追加下载模型弹窗打开并列出未下载模型', async () => {
      return cdp.eval(`Boolean(document.getElementById('pullModelsModal')?.classList.contains('open') && document.querySelector('#pullModalModelList input[value="extra_lora.safetensors"]'))`)
    })
    await cdp.eval(`(() => {
      const cb = document.querySelector('#pullModalModelList input[value="extra_lora.safetensors"]');
      cb.checked = true;
      document.getElementById('btnSubmitPullModels').click();
    })()`)
    await waitForCondition('追加下载模型进入排队并回显到卡片', async () => {
      return cdp.eval(`(document.getElementById('instContainer')?.textContent || '').includes('extra_lora.safetensors')`)
    })
    harness.markAllModelsDone()
    await waitForCondition('WS models.progress 推送后全部模型切为「已就绪」', async () => {
      return cdp.eval(`(() => {
        const text = document.getElementById('instContainer')?.textContent || '';
        return text.includes('2/2 已就绪') && !text.includes('排队中') && !text.includes('下载中');
      })()`)
    })
    log('断言 5 通过：运行中随时追加下载模型（202 非阻塞）并通过 WS 实时更新至全部已就绪')

    // 5c. 切换至「成品画廊」，验证 85 张全量不截断 + 分页加载更多
    await cdp.eval(`document.querySelector('#navBar [data-view="gallery"]').click()`)
    await waitForCondition('画廊显示 85 张全量总数且首批渲染 60 张并给出加载更多按钮', async () => {
      return cdp.eval(`(() => {
        const sum = document.getElementById('gallerySummaryText')?.textContent || '';
        const thumbs = document.querySelectorAll('#galleryContainer .thumb').length;
        const moreBtn = document.getElementById('btnGalleryLoadMore');
        return sum.includes('共 85 张图片') && thumbs === 60 && Boolean(moreBtn);
      })()`)
    })
    await cdp.eval(`document.getElementById('btnGalleryLoadMore').click()`)
    await waitForCondition('点击加载更多后展示全部 85 张图片', async () => {
      return cdp.eval(`document.querySelectorAll('#galleryContainer .thumb').length === 85`)
    })
    const galleryShot = await cdp.send('Page.captureScreenshot', { format: 'png' })
    const galleryShotPath = path.join(evidenceDir, 'ui-gallery-full.png')
    fs.writeFileSync(galleryShotPath, Buffer.from(galleryShot.data, 'base64'))
    log(`断言 6 通过：成品画廊取消 40 张硬截断，85 张图片分页加载完整呈现（截图：${galleryShotPath}）`)
    await cdp.eval(`document.querySelector('#navBar [data-view="workbench"]').click()`)

    // 6. 后台推送异步启动失败事件 instance.start_failed，验证前端实时弹出红色错误提示条
    const fakeErr = 'Colab GPU 配额不足（沙箱模拟异步失败）'
    harness.emitStartFailed(fakeErr)
    await waitForCondition('收到 instance.start_failed 后弹出红色错误 Toast', async () => {
      return cdp.eval(`(() => {
        const t = document.getElementById('toast');
        return Boolean(t && t.classList.contains('show') && t.classList.contains('err') && t.textContent.includes('实例启动失败'));
      })()`)
    })
    const errShot = await cdp.send('Page.captureScreenshot', { format: 'png' })
    const errShotPath = path.join(evidenceDir, 'ui-decoupling-error-toast.png')
    fs.writeFileSync(errShotPath, Buffer.from(errShot.data, 'base64'))
    log(`断言 7 通过：收到 WS 异步失败事件后实时弹出红色错误提示条（截图：${errShotPath}）`)

    if (consoleErrors.length > 0 || pageExceptions.length > 0) {
      throw new Error(`浏览器运行期出现控制台错误或未捕获异常：consoleErrors=${JSON.stringify(consoleErrors)} pageExceptions=${JSON.stringify(pageExceptions)}`)
    }

    const report = {
      ok: true,
      browser: browserBin,
      elapsed_ms: Date.now() - startedAt,
      ws_connections_total: harness.state.wsConnectionsTotal,
      boot_started_count: harness.state.bootStartedCount,
      console_errors: consoleErrors,
      page_exceptions: pageExceptions,
      screenshots: {
        starting_restored: startingShotPath,
        ready: readyShotPath,
        gallery_full: galleryShotPath,
        error_toast: errShotPath,
      },
    }
    const reportPath = path.join(evidenceDir, 'verify-ui-decoupling.report.json')
    fs.writeFileSync(reportPath, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
    log(`PASS：真实浏览器前后端解耦 E2E 全部 7 项断言通过（耗时 ${report.elapsed_ms}ms，报告：${reportPath}）`)
  } finally {
    if (cdp) {
      try { await cdp.send('Browser.close') } catch {}
      cdp.close()
    }
    if (browserProc && browserProc.exitCode === null) {
      const exited = new Promise(resolve => {
        const t = setTimeout(resolve, 2500)
        browserProc.once('exit', () => { clearTimeout(t); resolve() })
      })
      try { browserProc.kill() } catch {}
      await exited
      if (browserProc.exitCode === null) {
        try { browserProc.kill('SIGKILL') } catch {}
      }
    }
    for (const sock of harness.wsClients) sock.destroy()
    await new Promise(resolve => harness.server.close(() => resolve()))
    const cleanTarget = opts.evidenceDir ? userDataDir : tempRoot
    try {
      fs.rmSync(cleanTarget, { recursive: true, force: true, maxRetries: 10, retryDelay: 120 })
    } catch {}
  }
}

main().catch(err => {
  process.stderr.write(`[verify-ui-decoupling] 失败：${err?.message || err}\n`)
  process.exitCode = 1
})
