> 归属：[场景插件仓总入口](../README.md)

# 插件封装、离线自检与发布流程

本仓库严格遵循**三层解耦发布架构**与 **GitHub 静态索引托管范式**：

1. **源码层**：产出干净的独立插件二进制与清单 `plugin.json`，源码仓本身不含 GitHub API 调用与发布凭据。
2. **包装脚本层（`.dev-tools/release-plugin.mjs`）**：
   - 在仓外系统临时目录完成交叉编译与确定性压缩封装，对源码树保持零污染；
   - 执行离线自检：校验三段式正式 SemVer（拒绝四段式开发号上架）、执行 `--version` 与 `--manifest` 实机探测、核对 `plugin.json` 字段与压缩包入口、生成 `SHA256SUMS.txt`；
   - 构造 `eucli-release` 条目模板并转调本机 `eucli-release publish`。
3. **事务引擎层（`eucli-release`）**：预检远端 `catalog.json` 严格递增版本 → 先上传 GitHub Release 资产 → 原子更新本仓 `main` 分支的 `catalog.json`（冲突自动重试，索引写入失败自动回滚 Release）。

## 常用命令

```powershell
# 1. 只读预演（完整编译、打包、离线自检 + 远端索引预检，不写 GitHub）
node .dev-tools/release-plugin.mjs --id comfyui-colab --dry-run

# 2. 正式发布到 GitHub Release 并写回 catalog.json
node .dev-tools/release-plugin.mjs --id comfyui-colab
```
