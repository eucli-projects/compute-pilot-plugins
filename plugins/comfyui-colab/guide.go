package comfyuicolab

import (
	"fmt"
	"net/http"
	"strings"

	"compute-pilot-plugins/internal/protocol"
)

type pluginGuideEntry struct {
	slug       string
	title      string
	summary    string
	whenToRead string
	content    string
}

func (p *Plugin) guideEntries() []pluginGuideEntry {
	ver := protocol.ServerVersion
	pid := p.id
	if pid == "" {
		pid = PluginType
	}
	return []pluginGuideEntry{
		{
			slug:       "overview",
			title:      "ComfyUI × Colab 全景架构、开机流水线与 Profile 分组",
			summary:    "讲清 Google Colab 临时算力节点、Drive 无重权重整合包、开机 6 步冷启动流水线与 Profile 环境分组概念",
			whenToRead: "首次接手本插件或在新会话中快速理清云端 ComfyUI 整套运行机制时必读",
			content: fmt.Sprintf(`# ComfyUI × Colab 场景插件全景指南（v%s）

## 一、核心设计思想：代码与重权重彻底分离

Google Colab 算力节点是**按秒计费、停机即销毁**的临时虚拟机。为了做到「开机 2–3 分钟内就绪、停机零残留、版本可回滚」，本插件将云端资产拆成两条清晰边界：

1. **Google Drive 整合包（`+"`<drive_root>/env/<profile>/<profile>-vX.Y.Z.tar`"+`）**：
   - 包含完整的 ComfyUI 源码、已安装的自定义节点（`+"`custom_nodes/`"+`）、额外依赖声明（`+"`requirements_extra.txt`"+`）以及随包预置的可视化画布工作流（`+"`user/default/workflows/*.json`"+`）。
   - **明确排除**所有体积庞大的权重文件（`+"`*.safetensors` / `*.ckpt` / `*.gguf` / `*.bin`"+` 等）、`+"`.git`"+` 与临时输出，因此整包通常仅数十 MB，解压极快。
   - 通过同目录下的 `+"`latest.json`"+` 记录当前最新版本与历史回滚列表（默认保留最近 3 个版本）。
2. **动态模型直拉（开机按需落盘到 Colab 本地高速 SSD）**：
   - 每次开机前勾选本次要用的**模型组合包**或单个模型；启动脚本会按登记的相对子目录将权重直接拉进云端 `+"`/content/ComfyUI/models/<subdir>/<filename>`"+`，绝不塞进整合包，也不拖慢其他工作流的冷启动。

## 二、一次正式开机的解耦流水线（开机不等模型）

1. **分配算力与识别机房**：按选中的计费账号（独立进程级凭证隔离）与加速卡档位（如 `+"`L4` / `A100` / `G4` / `H100` / `T4` / `CPU`"+`）向 Colab 申请新 VM，并立刻解析出 Google Cloud 机房区域标签展示在卡片上。
2. **解压整合包与补齐非 Torch 依赖**：通过纯 Python Google Drive v3 流式拉取对应 Profile 的 `+"`.tar`"+` 并解压到 `+"`/content/ComfyUI`"+`，跳过 Colab 原生 PyTorch 后补装缺失依赖并同步画布工作流。
3. **拉起看门狗、模型下载服务、ComfyUI 与加密 SSH 隧道**：云端启动看门狗、仅回环监听的独立模型下载服务（配单次开机随机令牌鉴权）以及 `+"`127.0.0.1:8188`"+` ComfyUI；本机通过同一条加密 SSH 隧道同时映射 ComfyUI 与模型下载端口。
4. **立刻就绪并弹通知**：本机健康检查通过后，立刻将实例置为 `+"`ready`"+` 并触发系统通知，用户可马上打开 ComfyUI，**绝不阻塞在模型下载上**。
5. **通过 SSH 隧道直连后台异步拉模型（彻底绕开 Colab Jupyter 通道）**：开机勾选的模型直接通过 SSH 隧道下发到云端模型下载服务，3 路并发拉取并实时轮询回传每个文件的进度百分比、已下载大小与速率；即便本机网络短暂闪断，云端下载仍持续运行且重连后自动续传进度，下载期间双端看门狗自动保活防误退卡。
6. **运行中随时追加下载模型**：实例运行期间随时可通过工作台「追加下载模型」按钮或 CLI `+"`pull-models`"+` 动作动态补下更多组合包、模型库文件或临时直链，落位后在 ComfyUI 按 `+"`R`"+` 刷新即可使用。

## 三、Profile 环境分组与单/多实例建议

- **什么是 `+"`Profile`"+`**：整合包的独立版本线，例如 `+"`image`"+`（文生图/修图专用节点与工作流）或 `+"`video`"+`（视频专用节点与依赖）。不同 Profile 互不污染、各自维护 `+"`latest.json`"+`。
- **单实例 vs 多实例**：日常使用默认**只开 1 台 GPU 实例**即可——ComfyUI 原生会在收到不同工作流请求时自动管理显存并切换模型（队列串行执行，不并发爆显存）。仅当确实需要多张显卡同时并行出图时，才建议搭配多账号开启多个实例（系统会自动分配不冲突的本地端口与会话名）。
`, ver),
		},
		{
			slug:       "accounts-and-drive",
			title:      "多账号隔离池、网盘与 SSH 便携一键导入、看门狗与加密抢救",
			summary:    "说明多 Colab 账号并发隔离、纯 Go/Python Drive v3 便携凭证管理、双保险看门狗与断网加密抢救机制",
			whenToRead: "需要绑定/切换 Colab 账号、配置 Google Drive 整合包与抢救目录，或排查退卡/丢图保障机制时必读",
			content: fmt.Sprintf(`# 多账号池、便携网盘凭证与安全看门狗指南（v%s）

## 一、多 Colab 账号进程级隔离

本插件支持同时托管多个 Google Colab 账号（例如 Pro 与 Ultra 混用），每个账号的 ADC 授权凭据与会话索引独立存放在插件数据目录内，执行时通过子进程环境变量隔离，绝不互相覆盖、也绝不写脏系统全局配置：

- 查看账号池与汇总余额：`+"`compute-pilot plugin-api --plugin %s /accounts`"+`
- 刷新余额与实时费率：`+"`compute-pilot plugin-api --plugin %s --method POST /accounts/refresh`"+`
- 导入当前系统 Colab 账号：`+"`compute-pilot plugin-api --plugin %s --method POST /accounts/import-system`"+`
- 新增 Web OAuth 账号：`+"`POST /accounts/oauth/start`"+` 获取授权链接 → 完成授权后调用 `+"`POST /accounts/oauth/complete`"+`
- 更新标签/档位/默认账号：`+"`POST /accounts/update`"+`；移除无运行实例的账号：`+"`DELETE /accounts?id=<account_id>`"+`

## 二、Google Drive、加密抢救与便携 SSH 密钥（零 rclone 运行依赖）

为了做到「换机随数据目录整体迁移、运行期零依赖本机 rclone」，本插件已内置纯 Go / 纯 Python 的 Google Drive v3 客户端与兼容 rclone `+"`crypt`"+` 的加解密模块：

- **一键导入迁移**：若本机此前配置过 `+"`rclone`"+`，可在插件「模型与网盘」页点击「一键导入」，或调用：
  `+"`compute-pilot plugin-api --plugin %s --method POST --body-json '{}' /drive/import-rclone`"+`
  插件会自动解析 Drive OAuth 与配对的 `+"`crypt`"+` 加密抢救配置，复制到插件专属数据目录，并同时生成便携 Ed25519 SSH 密钥对。此后即便卸载 `+"`rclone`"+` 也能正常扫描网盘、离线打包、开机拉包与解密抢救图。
- **手动维护与状态查询**（所有接口仅返回脱敏状态，绝不回显明文密钥）：
  - 查询当前状态：`+"`compute-pilot plugin-api --plugin %s /drive/config`"+`
  - 手动更新网盘根目录或凭据：`+"`POST /drive/config`"+`；清除便携配置：`+"`DELETE /drive/config`"+`
  - 扫描网盘中各 Profile 的整合包版本与已存模型：`+"`compute-pilot action drive-scan --plugin %s`"+`

## 三、双保险看门狗与断网加密抢救

- **错峰双看门狗（无默认时长硬上限）**：只要仍在出图（含快速/预览任务）或后台下载模型，实例绝不会因运行时长被一刀切强停；仅在真正闲置超过阈值时自动退卡。本机闲置阈值默认 9 分钟（可在界面或 `+"`/prefs`"+` 的 `+"`idle_timeout_minutes`"+` 自由调节），云端兜底阈值自动错峰延后 4 分钟，若本机突然断网、休眠或崩溃，云端看门狗会在超过兜底阈值后自动自毁退卡止损。
- **断网加密抢救**：若配置了配对加密目录，云端看门狗在孤立停机前会先将未拉回的 `+"`ComfyUI/output`"+` 成品本地加密上传至 Drive 抢救区；本机恢复上线后执行 `+"`compute-pilot action rescue --plugin %s`"+`（或点击页面「拉取抢救图」）即可自动解密取回本地。
`, ver, pid, pid, pid, pid, pid, pid, pid),
		},
		{
			slug:       "models-and-bundles",
			title:      "私有模型库、自由子目录规则、模型组合包与 HuggingFace 令牌",
			summary:    "说明如何通过 CLI 或页面维护模型清单、自由子目录路径、一键模型组合包预设与 HF 令牌",
			whenToRead: "需要新增/删除模型下载源、为多组件新架构（扩散主模型+文本编码器+VAE+LoRA）建组合包，或排查开机模型下载时必读",
			content: fmt.Sprintf(`# 私有模型库、自由子目录与模型组合包指南（v%s）

## 一、核心原则：自由子目录 + 组合包预设

现代图像与视频生成架构（SDXL、Flux、Krea、MOSS、Anima 等）各自依赖不同数量的权重文件与目录结构。本插件绝不把目录名写死在枚举里，而是采用两层解耦设计：

1. **自由相对子目录（`+"`subdir`"+`）**：
   - 任何单模型只需登记 `+"`filename`"+`、`+"`subdir`"+`、`+"`url`"+` 三项；开机脚本会自动把它落盘到云端 `+"`ComfyUI/models/<subdir>/<filename>`"+`。
   - 常见合法子目录包括 `+"`checkpoints`"+`、`+"`diffusion_models`"+`、`+"`text_encoders`"+`、`+"`vae`"+`、`+"`loras`"+`、`+"`clip_vision`"+`、`+"`controlnet`"+`、`+"`latent_upscale_models`"+` 等，也支持安全的多级相对子目录（拒绝绝对路径与 `+"`..`"+` 穿越）。
   - 未来出现任何新架构目录，直接填写新 `+"`subdir`"+` 即可使用，无需修改插件代码。
2. **模型组合包（`+"`ModelBundle`"+`）**：
   - 把某套架构所需的全部权重（例如主模型 + 文本编码器 + VAE + 必备 LoRA）绑定为一个命名组合包。
   - 开机时只需勾选 1 个组合包，系统会自动展开并去重全部成员文件，开机阶段一次性并发预下载到云端 SSD，避免生成首图时卡在网络拉权重。

## 二、通过薄 CLI 维护模型与组合包

建议使用 `+"`--body-file <json文件>`"+` 或 stdin 管道传复杂 JSON：

- 查看全部模型：`+"`compute-pilot plugin-api --plugin %s /models`"+`
- 新增/更新模型：
  `+"`compute-pilot plugin-api --plugin %s --method POST --body-json '{\"filename\":\"example.safetensors\",\"subdir\":\"diffusion_models\",\"url\":\"https://...\"}' /models`"+`
- 删除模型：`+"`compute-pilot plugin-api --plugin %s --method DELETE --query filename=example.safetensors /models`"+`
- 查看全部组合包：`+"`compute-pilot plugin-api --plugin %s /model-bundles`"+`
- 新增/更新组合包：
  `+"`compute-pilot plugin-api --plugin %s --method POST --body-json '{\"id\":\"kit-a\",\"name\":\"套件名称\",\"description\":\"说明\",\"models\":[\"main.safetensors\",\"te.safetensors\",\"vae.safetensors\"]}' /model-bundles`"+`
- 删除组合包：`+"`compute-pilot plugin-api --plugin %s --method DELETE --query id=kit-a /model-bundles`"+`

## 三、运行中随时追加下载模型（不重启实例、不阻塞调用）

实例处于运行中（`+"`ready`"+`）时，可随时通过命令行或界面向正在运行的机器下发新的模型下载任务（自动去重已有项、允许重试失败项、后台异步执行并推送逐文件进度）：

- 按组合包追加下载：
  `+"`compute-pilot action pull-models --plugin %s --params-json '{\"instance_id\":\"primary\",\"selected_bundles\":[\"kit-a\"]}'`"+`
- 按模型库文件名追加下载：
  `+"`compute-pilot action pull-models --plugin %s --params-json '{\"instance_id\":\"primary\",\"selected_models\":[\"extra.safetensors\"]}'`"+`
- 直接指定临时直链追加下载：
  `+"`compute-pilot action pull-models --plugin %s --params-json '{\"instance_id\":\"primary\",\"models\":[{\"filename\":\"style.safetensors\",\"subdir\":\"loras\",\"url\":\"https://...\"}]}'`"+`

## 四、HuggingFace 私有/受限仓库令牌

- 查询脱敏状态：`+"`compute-pilot plugin-api --plugin %s /credentials`"+`
- 保存令牌到插件专属数据目录：`+"`compute-pilot plugin-api --plugin %s --method POST --body-json '{\"hf_token\":\"hf_...\"}' /credentials`"+`
- 清除令牌：`+"`compute-pilot plugin-api --plugin %s --method DELETE /credentials`"+`
`, ver, pid, pid, pid, pid, pid, pid, pid, pid, pid, pid, pid, pid),
		},
		{
			slug:       "offline-pack",
			title:      "CPU 离线打包、自定义节点试启防冲突门禁与随包携带工作流",
			summary:    "详解 build-assets 离线打包全参数、ComfyUI 内核升级、插件装包、冲突拦截门禁以及把画布工作流打包进 Drive 整合包的标准流程",
			whenToRead: "准备升级云端 ComfyUI 版本、安装/更新自定义节点插件，或把可视化画布工作流更新进 Drive 整合包时必读",
			content: fmt.Sprintf(`# CPU 离线打包与整合包维护指南（v%s）

## 一、为什么把「改环境」和「正式跑图」彻底拆开

正式开 GPU 跑图时，云端只做「解压现有 `+"`.tar`"+` → 拉模型 → 接单」，绝不回写 Google Drive 整合包。所有会改变 ComfyUI 本体、自定义节点或预置画布工作流的操作，都通过独立的 **`+"`build-assets`"+` 离线打包动作**在免费或极低成本的 **CPU 实例**上完成，做到：

- 零 GPU 算力浪费；
- 打包完成后自动释放打包机；
- 新版本自动递增写入 Drive 并更新 `+"`latest.json`"+`，旧版本保留在 `+"`history`"+` 中随时可回滚。

## 二、打包前防冲突试启门禁（Smoke-Start Gate）

自定义节点之间极易出现 Python 依赖冲突或导入失败。`+"`build-assets`"+` 在封包上传前默认强制执行**试启门禁**：

1. 安装 `+"`requirements.txt`"+` 与各节点汇总的 `+"`requirements_extra.txt`"+`（自动过滤 PyTorch 族包）；
2. 在临时端口以 `+"`--cpu`"+` 模式真实试启动 ComfyUI；
3. 校验 `+"`/system_stats`"+` 与 `+"`/object_info`"+` 均返回 HTTP 200；
4. 扫描启动日志，若检测到任意 `+"`(IMPORT FAILED)`"+` 或节点导入异常，**立即中止打包并报错**，绝不把坏包覆盖到 `+"`latest.json`"+`！

## 三、标准 CLI 调用方式与完整参数说明

执行命令（推荐使用 `+"`--params-file`"+` 传递 JSON，并加长超时）：

`+"```"+`text
compute-pilot action build-assets --plugin %s --params-file build_params.json
`+"```"+`

`+"`build_params.json`"+` 支持的全部字段：

- `+"`profile`"+`（字符串，默认 `+"`image`"+`）：目标环境分组名。
- `+"`hardware`"+`（字符串，默认 `+"`CPU`"+`）：打包机规格，通常保持 `+"`CPU`"+` 即可。
- `+"`pack_env`"+`（布尔，打包环境时设为 `+"`true`"+`）：是否执行 ComfyUI 环境打包。
- `+"`incremental`"+`（布尔）：
  - `+"`true`"+`：从当前 `+"`latest`"+` 整合包解压增量追加节点或更新工作流；
  - `+"`false`"+`：全新拉取官方最新 ComfyUI 主线重新构建（升级 ComfyUI 核心版本时用）。
- `+"`version`"+`（字符串，可选）：显式指定版本号如 `+"`v1.2.0`"+`；留空则自动把当前版本末位 patch +1。
- `+"`custom_nodes`"+`（字符串数组，可选）：要克隆并汇总依赖的自定义节点 Git 仓库地址列表。
- `+"`workflows`"+`（键值对象，可选）：`+"`{\"01-demo.json\": \"{...}\"}`"+`，内联传入要随包打进 `+"`ComfyUI/user/default/workflows/`"+` 的画布工作流 JSON。
- `+"`workflow_files`"+`（字符串数组，可选）：本机 `+"`.json`"+` 画布工作流文件路径列表，插件会在分配 Colab 前先校验文件存在与 JSON 合法性，再随配置原子打包进整合包。
- `+"`replace_workflows`"+`（布尔，默认 `+"`false`"+`）：设为 `+"`true`"+` 时会先清空整合包内旧工作流再写入本次传入的新列表；默认 `+"`false`"+` 为按文件名增量覆盖。
- `+"`keep_versions`"+`（整数，默认 `+"`3`"+`）：Drive 中保留的历史版本数量，超出部分自动清理。
- `+"`skip_smoke_check`"+`（布尔，默认 `+"`false`"+`）：仅在排错调试时可临时跳过试启门禁，日常强烈建议保持 `+"`false`"+`。

## 四、打包完成后的验收

打包结束后运行 `+"`compute-pilot action drive-scan --plugin %s`"+` 即可在插件页和命令行看到最新整合包版本号与大小；下次开机选择「自动使用 latest」即会生效。
`, ver, pid, pid),
		},
		{
			slug:       "workflows-and-clients",
			title:      "ComfyUI 无状态 API 原理、画布工作流与外部客户端分工",
			summary:    "厘清 ComfyUI WebUI 画布工作流与外部 API 客户端（如 AI Draw）各自持有哪份工作流，以及自动拉图同步开关的使用时机",
			whenToRead: "制作/分发工作流、接入外部画图客户端，或决定是否开启自动拉图到插件画廊时必读",
			content: fmt.Sprintf(`# 工作流两种格式与外部客户端分工指南（v%s）

## 一、必须分清的两套工作流格式与归属

ComfyUI 本身对「界面画布」和「HTTP API 执行」采用两套完全不同的 JSON 结构：

1. **可视化画布工作流（UI Canvas Format）—— 打包进 Drive 整合包**
   - 包含节点位置、尺寸、连线、子图与分组信息，存放在云端 `+"`ComfyUI/user/default/workflows/`"+`。
   - **归属与用途**：通过 `+"`build-assets`"+` 的 `+"`workflows`"+` / `+"`workflow_files`"+` 打包进整合包；当用户在浏览器打开 ComfyUI WebUI 时，会在左侧「工作流」面板直接列出，开箱即用。
   - **最佳实践**：若模板包含非必装的可选 LoRA 节点，建议保留节点但默认设为 **Bypass（跳过，`+"`mode: 4`"+`）**，避免缺失可选文件时弹窗报错；若模板自带 LLM 提示词改写（如 `+"`prompt_enhance`"+`），默认关闭以确保提示词忠实执行。
2. **API 执行工作流（Prompt API Format）—— 由外部客户端自行持有**
   - ComfyUI 原生 `+"`POST /prompt`"+` 接口是**无状态**的：服务端不支持「按文件名调用某个已存工作流」，调用方每次必须把完整的节点 DAG JSON 直接发给 ComfyUI。
   - **归属与用途**：由外部消费端（例如 AI Draw 或自动化脚本）各自保存和管理 API 版工作流，运行时把请求直接发往本实例映射的本地地址 `+"`http://127.0.0.1:<local_port>`"+`。本调度插件只负责把算力与 ComfyUI 跑稳、把所需模型与自定义节点准备好。

## 二、自动拉图同步开关（避免双份存图）

本插件支持一个显式持久化的偏好开关 `+"`auto_sync_outputs`"+`（默认开启，绝不做隐式自动切换）：

- **开启（`+"`true`"+`）**：运行期间定时轮询 ComfyUI `+"`/history`"+` 并在停机前做最后一次清扫，把成品自动拉回到本插件画廊。适合在浏览器直接用 ComfyUI WebUI 手动画图，防止退卡丢图。
- **关闭（`+"`false`"+`）**：完全跳过后台与停机前拉图。适合通过自带成品库的外部客户端调 API 生图，避免同一张图在外部客户端与本插件画廊各存一份。

命令行读写开关：
- 查看：`+"`compute-pilot plugin-api --plugin %s /prefs`"+`
- 修改：`+"`compute-pilot plugin-api --plugin %s --method POST --body-json '{\"auto_sync_outputs\":false}' /prefs`"+`
`, ver, pid, pid),
		},
	}
}

func (p *Plugin) handleGuideIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET"})
		return
	}
	entries := p.guideEntries()
	topics := make([]protocol.GuideTopicSummary, 0, len(entries))
	for _, e := range entries {
		topics = append(topics, protocol.GuideTopicSummary{
			ID:         e.slug,
			Title:      e.title,
			Summary:    e.summary,
			WhenToRead: e.whenToRead,
			Source:     p.id,
			SourceName: "ComfyUI × Colab",
			Version:    protocol.ServerVersion,
		})
	}
	writeJSON(w, http.StatusOK, protocol.GuideIndexResponse{
		Source:  p.id,
		Version: protocol.ServerVersion,
		Topics:  topics,
	})
}

func (p *Plugin) handleGuideArticle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET"})
		return
	}
	slug := strings.ToLower(strings.Trim(strings.TrimPrefix(r.URL.Path, "/guide/"), "/"))
	if slug == "" || slug == "list" {
		p.handleGuideIndex(w, r)
		return
	}
	for _, e := range p.guideEntries() {
		if e.slug == slug {
			writeJSON(w, http.StatusOK, protocol.GuideArticleResponse{
				GuideTopicSummary: protocol.GuideTopicSummary{
					ID:         e.slug,
					Title:      e.title,
					Summary:    e.summary,
					WhenToRead: e.whenToRead,
					Source:     p.id,
					SourceName: "ComfyUI × Colab",
					Version:    protocol.ServerVersion,
				},
				Content: strings.TrimSpace(e.content),
			})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"message": fmt.Sprintf("unknown guide topic %q", slug)})
}
