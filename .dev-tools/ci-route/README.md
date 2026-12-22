> 归属：[开发工具区](../README.md)

# ci-route：重型验证默认云端 CI 路由器

让 `compute-pilot-plugins` 的重型全量验证入口（`verify-all`）在入口层默认走 GitHub Actions 云端双平台 CI，避免开发机因 Go 竞态单测、Python 静态检查与无头浏览器 UI 解耦 E2E 验收卡顿，同时把纯本机全量能力完整保留在 `verify-all-local` 兜底动作中。

## 工作流与安全守卫

1. **防套娃守卫**：检测到 `GITHUB_ACTIONS=true` 或 `CI=true` 时立刻拒绝递归调用（退出码 `2`），提示改用本机动作 `verify-all-local` 或底层原子。
2. **绝不擅自推送草稿**：先核验工作区零未提交改动、非游离 HEAD、分支已推送且本地 `HEAD` 与远端 `origin/<branch>` 提交哈希完全一致；任一条件不满足则给出 `git push` 或离线改用 `verify-all-local` 的指引并退出（退出码 `2`）。
3. **低频接管与结果复用**：
   - 若当前 `HEAD` 已有已完成的云端 CI 记录：通过则直接汇报并秒退 `0`，失败则打印 `--log-failed` 末尾并退出 `1`（传入 `-rerun` 可强制重跑）；
   - 若正在运行：以 `--interval 30` 低频间隔接管 `gh run watch --exit-status`；
   - 若尚未触发：等待 3 秒复查后自动执行 `gh workflow run ci.yml --ref <branch>` 并低频跟踪到结束。

## 调用方式

通过仓库根 `eucli-run.json`（及 Linux `.dev-tools/run-action.sh`）暴露：

```bash
eucli-run run compute-pilot-plugins verify-all        # 默认走云端 CI
eucli-run run compute-pilot-plugins verify-all-local  # 显式本机全量运行

./.dev-tools/run-action.sh verify-all                 # Linux/macOS 默认走云端 CI
./.dev-tools/run-action.sh verify-all-local           # Linux/macOS 显式本机全量运行
```
