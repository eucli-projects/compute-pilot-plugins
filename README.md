# Compute Pilot 插件目录索引仓（compute-pilot-plugins）

本仓库是 Compute Pilot 插件生态的**纯静态目录索引仓库**，仅托管供客户端与宿主机插件商店 O(1) 直读的聚合清单 `catalog.json`。

## 仓库定位与职责边界

- **本仓库（`eucli-projects/compute-pilot-plugins`）**：纯目录索引仓，核心维护 `catalog.json`（含各插件最新版本元数据、平台下载校验信息以及 `versions` 历史版本快照），不存放插件源码、发布构建工作流或 GitHub Releases 资产；随仓仅附带零依赖的 `catalog.json` 结构与完整性校验脚本及云端 CI / 文档门禁。
- **独立插件仓库**：每个垂直场景插件拥有各自独立的源码仓库与 GitHub Releases 分发资产，并通过三层云端发布体系中的 **Compute Pilot 领域发布中枢** [`eucli-projects/compute-pilot-release-workflows`](https://github.com/eucli-projects/compute-pilot-release-workflows)（运行时动态拼装通用核心层 [`eucli-projects/release-workflows`](https://github.com/eucli-projects/release-workflows)）在手动触发发布流程时原子更新本仓 `main` 分支的 `catalog.json`。

## 已收录插件仓库

| 插件 ID | 名称 | 源码与 Releases 仓库 |
| :--- | :--- | :--- |
| `comfyui-colab` | ComfyUI × Colab | [`eucli-projects/colab-comfyui-cp-plugin`](https://github.com/eucli-projects/colab-comfyui-cp-plugin) |

## 目录文件说明

| 路径 | 说明 |
| :--- | :--- |
| `catalog.json` | 由 `eucli-projects/compute-pilot-release-workflows` + `eucli-projects/release-workflows` 事务化维护的静态插件目录索引（聚合数组模式，字段 `plugins`，附带每插件 `versions` 历史快照） |
| `.dev-tools/validate-catalog.mjs` | 零依赖 `catalog.json` 语法、Schema、下载来源白名单、SHA-256、平台与资产一致性及历史版本完整性校验脚本（配套单测 `.dev-tools/validate-catalog.test.mjs`） |
| `.github/workflows/ci.yml` | 推送与 PR 自动在 Linux / Windows 双平台执行校验脚本单测与 `catalog.json` 完整性校验 |
| `.github/workflows/doc-check.yml` | 调用 `eucli-projects/eucli-doc-manager` 复用工作流执行严格文档结构门禁（`edm check --strict .`） |

## 本地验证

```powershell
# 运行 catalog 校验器单元测试
node --test .dev-tools/validate-catalog.test.mjs

# 校验当前 catalog.json 完整性
node .dev-tools/validate-catalog.mjs catalog.json

# 执行文档 1-hop 结构严格体检（对应云端 Doc Check 门禁）
edm check --strict .
```
