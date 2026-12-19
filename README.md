> 当前正式版：**4.1.0**（Go + Wails v2 自包含版），见 [下载发行包](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.1.0)、[更新记录](CHANGELOG.md) 与 [重构验收报告](docs/验收报告-Go与Wails全量重构.md)。桌面版是每用户精简安装包（约 `8.1 MiB`，安装后仅 **3 个文件**，复用系统 WebView2，零 Python/Qt/V8 依赖），与本机 Web 共用同一份后台与工作区；旧版 Python 代码已完整归档于 Git 标签 `archive/python-v3.2.30`。

# StockAI

股票与贵金属研究、AI 解释、模拟交易和历史回测工具。后端与桌面壳采用 **Go + Wails v2**（纯 Go 零 CGO，内嵌 SQLite `3.54.1` 与原生 `age` 加密），前端采用 **Vue 3 + TypeScript + ECharts**，支持 Windows 桌面与浏览器共用一套本地数据，也提供独立单二进制 Linux 公网多用户模式与同步 Hub。

## Windows 桌面安装包（4.1.0）

主交付为 **`StockAI-4.1.0-Setup.exe`**（约 `8.10 MiB`）。运行安装包后从开始菜单打开 StockAI，托盘或菜单「打开 Web 版」连接同一份本机后台与数据；包含研究工作台、项目助手、加密同步、在线自动更新与远程 HTTPS 独立窗口。不需要另装 Python、Node.js 或部署 Linux，也不要求管理员权限。程序装在 `%LOCALAPPDATA%\Programs\StockAI`。

首次创建本机账号后即可使用；从旧版 `v3.2.x` 覆盖或应用内升级时，自动无损继承 `%LOCALAPPDATA%\StockAI\workspace` 全部研究数据、主密钥、备份身份与凭据。关闭窗口驻留托盘，选择「退出 StockAI」停止本机服务。

**所有交易均为模拟；项目没有真实证券账户接入或实盘下单接口。**

[下载当前正式版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.1.0) · [桌面版指南](docs/Windows-EXE使用说明.md) · [公网与 Hub 部署指南](deploy/go/README.md) · [打包说明](docs/打包说明.md) · [更新记录](CHANGELOG.md)

![StockAI 本地版研究总览](docs/screenshots/dashboard.jpg)

## 可以做什么

- **行情观察**：自选股票、ETF、指数及黄金白银，展示行情来源、时间、币种、单位和数据缺口。
- **研究报告**：标准版早报、完整版复盘、定时归档；模型不可用时生成带原因的规则报告。
- **风险与预算检查**：检查证券状态、证据时效、交易单位、费用和预算；候选最多三只，也可以为零。
- **模拟交易**：虚拟资金、限价委托、现金与持仓预留、T+1、费用、滑点和交易流水。
- **历史回测**：收盘信号、后续开盘撮合、样本内外划分、费用敏感性，以及带 SHA256 的快照重演。
- **个人研究空间**：公网模式提供邀请注册、邮箱验证、个人自选/报告/模拟账户/回测、模型配置和任务队列。
- **研究工作台与 AI 助手**：数据就绪度、条件提醒、研究日志、组合风险和课题实验；全局助手与独立页面共用会话、草稿及资料引用。
- **任务中心与跨端同步**：集中查看任务、日志和安全重试；可选 HTTPS WebDAV 或独立 Hub 加密同步，管理设备、冲突与恢复点。
- **备份与恢复**：本地 ZIP 备份；公网模式提供加密备份、离线恢复、主密钥轮换和账号注销流程。

## 选择运行模式

| | Windows 桌面版 | 独立 Web 研究站点 | 独立同步 Hub |
| --- | --- | --- | --- |
| 适用场景 | 自己在电脑上研究，桌面与本机 Web 共用数据 | 在 Linux 服务器上供多个用户分别使用 | 为各研究端保存加密同步资料 |
| 入口 | `StockAI-4.1.0-Setup.exe`（`go/cmd/stockai-desktop`） | `stockai-server --mode cloud`，由 Caddy 提供 HTTPS | `stockai-hub serve`，独立域名和数据卷 |
| 默认地址 | `http://127.0.0.1:8765`，占用时顺延 | 配置的 HTTPS 域名，容器内部端口 8766 | 配置的 HTTPS 域名，容器内部端口 8770 |
| 模型服务 | 个人模型配置，含本机 Ollama 与本机 OpenAI 兼容服务 | MiniMax、OpenAI 兼容 HTTPS 服务、服务器端 Ollama | 不运行模型或研究任务 |
| 个人数据 | `%LOCALAPPDATA%\StockAI\workspace` | 独立研究数据卷，按用户隔离 | 密文业务对象和独立控制卷 |
| 操作说明 | [桌面指南](docs/Windows-EXE使用说明.md) | [部署与迁移](deploy/go/README.md) | [Hub 部署](deploy/go/README.md) |

当前研究工作台、桌面安装包、服务端与 Hub 统一版本为 **4.1.0**；`stockai-server --mode local` 继续完整保留原本地模式 2.0.0 全部 49 条接口。旧 Python 实现与构建工具已完整归档于 Git 标签 `archive/python-v3.2.30`。

## 历史归档与旧版部署说明

旧版 Python/PySide6 实现（`backend/`、`desktop/`、`tests/*.py` 及旧部署/打包脚本）已完整归档于 Git 标签 [`archive/python-v3.2.30`](https://github.com/EdgarLi-Xun/StockAI/tree/archive/python-v3.2.30)，不再在 `main` 分支维护。

- **原源码本地版（`v2.0.0`）**：仍可在 [v2.0.0 Release](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v2.0.0) 获取历史 `StockAI-2.0.0-Windows.zip`；新用户与日常使用请直接下载最新 Go + Wails v2 安装包。
- **公网多用户版与同步 Hub 部署**：请使用精简 Alpine 容器配置与单静态二进制，详见 [deploy/go/README.md](deploy/go/README.md)；数据卷与既有 `v3.2.x` 部署兼容。
- **从源码开发与前端调试**：前端热更新 `npm --prefix frontend run dev`（默认 `127.0.0.1:5173`，代理 `/api` 至 `127.0.0.1:8765`）；后端调试运行 `go run ./cmd/stockai-server --mode cloud --dev --port 8765` 或在 `go/cmd/stockai-desktop` 下启动桌面端。

### 本地模型与首次研究

在本机运行 Ollama，使设置中的服务地址和模型名与实际安装一致。默认地址为 `http://127.0.0.1:11434`，模型离线时仍可进行行情、风险与预算计算并生成规则报告；价格、交易资格、预算、数量和来源由程序计算，模型仅生成经过校验的定性解释。

首次同步后，在证券详情核查官方上市、停复牌、公告与交易规则证据，并在系统设置确认费率。证据未知、过期或费用后超预算的证券不会进入候选。具体操作与回测数据格式见 [本地指南](docs/LOCAL.md) 和 [历史数据导入](docs/HISTORICAL-DATA.md)。

## 测试与打包

需要 **Go 1.24+**（当前使用 `1.26.0`）、**Node.js 22+** 与 Windows 打包所需的 **Inno Setup 6**：

```powershell
npm --prefix frontend ci
node --test tests/frontend-*.test.mjs
npm --prefix frontend run build
npm --prefix frontend run build:public

$env:CGO_ENABLED = '0'
Push-Location go; go vet ./...; go test -count=1 ./...; Pop-Location

powershell -NoProfile -ExecutionPolicy Bypass -File scripts\build-go-windows.ps1 -SkipFrontend -OutputDir dist
powershell -NoProfile -ExecutionPolicy Bypass -File scripts\build-go-linux.ps1 -OutputDir dist
```

详细打包步骤见 [打包说明](docs/打包说明.md)，容器部署见 [deploy/go/README.md](deploy/go/README.md)。

## 项目结构与文档

```text
go/
  cmd/
    stockai-desktop/   Wails v2 Windows 桌面主程序（内嵌本地 166 路由后端）
    stockai-server/    统一服务端二进制（--mode cloud|local 及离线运维 CLI）
    stockai-hub/       独立同步 Hub 二进制及 CLI
  internal/            core / db / engine / collectors / ai / sync / upgrades / cloud / local / hub / desktop
frontend/              Vue 3 + TypeScript + Vite + ECharts
config/                提示模板与知识库配置
deploy/go/             精简 Alpine Dockerfiles、Caddyfile 与 Compose 编排
scripts/               Windows 安装包（Inno Setup 6）与 Linux 静态交叉编译脚本
tests/                 前端单元测试（tests/frontend-*.test.mjs）
docs/                  使用指南、实施方案、验收报告与发行说明
```

| 文档 | 内容 |
| --- | --- |
| [本地版完整指南](docs/LOCAL.md) | 研究流程、模拟交易、回测、调度、备份、升级与卸载 |
| [公网部署指南](deploy/go/README.md) | 初始化、迁移、模型配置、备份恢复与注销 |
| [历史数据格式](docs/HISTORICAL-DATA.md) | 导入字段、规则与证据格式 |
| [局域网与代理](docs/LAN.md) | LAN 设置和内网 HTTPS 代理示例 |
| [公网产品需求](docs/PRD-公网多用户与模型接入.md) | 账号与个人模型接入范围 |
| [研究增强与 AI 助手完整需求](docs/PRD-研究工作台与AI助手-完整需求.md) | 新增需求统一入口：流程、默认值、计算、异常、恢复和 78 个验收编号 |
| [研究增强与 AI 助手验收清单](docs/验收清单-研究工作台与AI助手.md) | 65 项受控通过、13 项真实服务或目标环境待联调 |
| [研究工作台增强需求](docs/PRD-研究工作台增强.md) | 本轮七项增强的范围、优先级与验收标准 |
| [项目内 AI 对话需求](docs/PRD-项目内AI对话.md) | 右下角悬浮助手、独立对话页、报告追问及授权范围；双入口已实现，目标手机待验 |
| [AI 助手双入口验收](docs/验收清单-AI助手双入口.md) | 7 项通过、1 项目标手机验收阻塞；共用会话和任务、手机适配及身份隔离 |
| [同步与独立部署需求](docs/PRD-同步与独立部署.md) | 自建 Hub / WebDAV、桌面与 Web 分开部署；已交付预览实现，目标环境验收见配套清单 |
| [同步与独立部署验收清单](docs/验收清单-同步与独立部署.md) | 19 项受控通过、13 项阻塞，保留实际 NAS、跨机等目标环境待验条件 |
| [版本升级与回滚需求](docs/PRD-版本升级与回滚.md) | 桌面/Web/Hub 版本检查、可信包验证、迁移与失败恢复；已交付预览实现，目标环境仍待验 |
| [版本升级与回滚验收清单](docs/验收清单-版本升级与回滚.md) | 21 项受控通过、11 项阻塞，区分升级前失败和新数据写入后的回退 |
| [架构决策](docs/adr/) | 模型所有权、多用户边界、管理权限和恢复策略 |
| [版本更新记录](CHANGELOG.md) | v2.0.0 及当前预览版的功能范围与版本说明 |

遇到问题时，请附上运行模式、操作系统、版本号、复现步骤和脱敏日志，到 [Issues](https://github.com/EdgarLi-Xun/StockAI/issues) 反馈。请勿上传数据库、API Key、邮件密码或备份私钥。

## 研究工作台与项目助手（本轮新增）

公网 Web 入口新增就绪度、用量上限、条件提醒、版本化研究日志、组合风险、课题实验及项目助手/报告追问。开发预览使用独立的 `http://127.0.0.1:8766`；原本地版 `8765` 保持独立。

操作与恢复控制状态保护见 [使用说明](docs/使用说明-研究工作台与AI助手.md)，执行结果和真实服务待验事项见 [本轮验收记录](docs/验收记录-研究工作台与AI助手.md) 及 [78项登记](docs/验收清单-研究工作台与AI助手.md)。

2026-11-02 的历史交付为 `3.1.0-preview.1`，包名 `dist/StockAI-3.1.0-preview.1-Public.zip`；研究数据增量升级到 schema 2。当天续开发补齐修订历史、稳定重试、提醒续期、组合分段与助手资料校验，完整回归及 20 用户测量的脱敏证据随文档分发。
