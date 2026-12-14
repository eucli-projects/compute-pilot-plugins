# Compute Pilot 场景插件仓（compute-pilot-plugins）

本仓库独立存放 Compute Pilot 的**可复用领域模块**、**垂直场景插件可执行体**，以及面向客户端与宿主机直读的**静态插件发布索引**（`catalog.json`）。

## 目录导航

| 路径 | 职责说明 |
| :--- | :--- |
| `modules/colab/` | 独立可复用、带自动化单测的 Google Colab 多账号隔离池、硬件规格、算力通道、余额账本与网盘快照模块 |
| `modules/comfyui/` | 独立可复用、带自动化单测的 ComfyUI 推理客户端、模型清单、便携令牌与远端引导脚本模块 |
| `plugins/comfyui-colab/` | 组合上述模块的垂直场景插件实现、清单（`plugin.json`）与固定视口自托管控制台前端 |
| `cmd/comfyui-colab-plugin/` | 外置进程插件独立可执行体入口（遵循 Compute Pilot v1 回环 HTTP+JSON+NDJSON 协议） |
| `catalog.json` | 由 `eucli-release` 事务化维护的静态插件发布索引，供宿主机插件商店 O(1) 直读 |
| [插件封装与发布流程](./docs/plugin-packaging.md) | 离线封装自检、版本号规则与调用 `eucli-release` 上架指南 |

## 独立开发与测试

```powershell
# 运行全仓竞态单元测试（验证模块独立性与场景插件装配）
go test -count=1 -race ./...

# 本地离线打包 + 预演发布（不触碰 GitHub）
node .dev-tools/release-plugin.mjs --id comfyui-colab --dry-run
```
