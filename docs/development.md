> 归属：[场景插件仓总入口](../README.md)

# 开发、验证与云端 CI

`compute-pilot-plugins` 按“**轻量本机秒跑、重活 `verify-all` 默认走云端 CI、离线用 `verify-all-local` 兜底**”分层编排验证入口，所有动作以仓库根 `eucli-run.json` 为单一事实源。

## 动作分层（eucli-run）

```powershell
# 轻量入口（默认本机运行）
eucli-run run compute-pilot-plugins verify-static     # atom-static-lint + atom-secret-scan + atom-test-secret-scan + atom-test-governance
eucli-run run compute-pilot-plugins verify-unit       # atom-test-go-race + atom-test-devtools
eucli-run run compute-pilot-plugins verify-fast       # verify-static + verify-unit（不含无头浏览器 E2E）

# 重型全量入口（默认通过 ci-route 路由到双平台云端 CI；未提交或未推送时拦截并给出指引）
eucli-run run compute-pilot-plugins verify-all        # 默认走云端 GitHub Actions CI（低频 30 秒接管，已绿 SHA 秒级复用）

# 本机兜底入口（离线或在当前机器显式执行全量静态、测试与 UI 解耦 E2E）
eucli-run run compute-pilot-plugins verify-all-local  # verify-static + verify-unit + atom-ui-decoupling

# 只读 CI 查询（低频友好，严禁 3 秒高频轮询）
eucli-run run compute-pilot-plugins ci-status         # 查看最近 5 次云端 CI 状态
eucli-run run compute-pilot-plugins ci-watch -- <id>  # 按 30 秒间隔跟踪指定 CI Run（透传退出码）
```

所有 `atom-*` 底层原子均可单独直调；`verify-all` 经 [`.dev-tools/ci-route`](../.dev-tools/ci-route/README.md) 路由到云端 CI，内置防递归守卫（检测到 `GITHUB_ACTIONS=true` 或 `CI=true` 立即以退出码 `2` 拦截），与 `.github/workflows/ci.yml` 互不嵌套。

## Linux / macOS 动作调度

在 Linux / macOS 下可直接通过 `.dev-tools/run-action.sh` 调度同等动作：

```bash
./.dev-tools/run-action.sh --list
./.dev-tools/run-action.sh verify-static
./.dev-tools/run-action.sh verify-unit
./.dev-tools/run-action.sh verify-fast
./.dev-tools/run-action.sh verify-all        # 默认走云端 CI
./.dev-tools/run-action.sh verify-all-local  # 纯本机兜底
```

## 双平台云端 CI

[`.github/workflows/ci.yml`](../.github/workflows/ci.yml) 在 `ubuntu-latest` 与 `windows-latest` 上直接调用底层原子（从不调用默认走云端的 `verify-all`）：

- **Verify**：主模块与 `.dev-tools` 模块的 `golangci-lint`（共享仓根 `.golangci.yml`）、Python `ruff` 与 `py_compile`、`gitleaks` 密钥扫描与自测、主模块与 `.dev-tools` 竞态单测（含治理契约与属性测试），以及无头浏览器 UI 解耦 E2E 验收。
- **Build**：交叉构建并上传 `windows-x86_64`、`linux-x86_64`、`linux-aarch64` 三平台的 `comfyui-colab-plugin` 二进制产物。

<!-- edm-dep: eucli-run.json @ 9490c9cd181a -->
<!-- edm-dep: .github/workflows/ci.yml @ 8e96d4461061 -->
