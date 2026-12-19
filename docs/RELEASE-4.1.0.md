# StockAI 4.1.0

2026-12-19 功能与体验升级正式版。

## 本次更新

- **在线自动更新闭环**：桌面端完整接通 GitHub Releases 版本检查、域名白名单校验、ASCII LF `.sha256` 核验、流式 HTTPS 下载（进度/暂停/取消）、缓存清理及 `runUpgradeHelper` 静默暂存 → `--upgrade-probe` 健康探针 → 原子替换重启流程；新增在途任务与未保存草稿阻断检查。
- **自包含精简安装包（3 文件）**：前端构建产物 `frontend/dist-public` 与帮助知识库通过 `embed.FS` 内嵌至 `StockAI.exe`，安装脚本自动清理旧 `{app}\_internal`、`frontend`、`config`、`docs` 目录，安装后仅保留 `StockAI.exe`、`unins000.exe`、`unins000.dat` 共 **3 个文件**（安装包约 **`8.10 MiB`**）。
- **原生图标、PE 版本属性与托盘图标**：通过 `gen-winres` 将 `StockAI.ico`、中英文 `VS_VERSIONINFO`、Per-Monitor V2 DPI 及 Win10/11 清单编入 `StockAI.exe`；系统托盘改为优先按小图标尺寸加载内嵌品牌图标。
- **远程 HTTPS 独立桌面窗口**：`--remote-url https://...` 拉起独立 WebView2 窗口并使用隔离配置目录 `webview2-remote/<pid>`，在 JS 与 Go 端双重锁定来源域名后注入 `window.stockaiLogin` 凭据管理器桥接。
- **回测性能再翻倍**：惰性解析 OHLC/涨跌停 `Decimal`、缓存止损阈值并引入边界保护的 `int64` 分值/浮点快速路径；5,000 根 K 线 9 路并发 + `buy_hold` 实测从 `22.75 ms/op` 降至 **`11.39 ms/op`**（较 Python 基线提速 **47.4×**），内存分配降 **64.1%**、分配次数降 **73.8%**。
- **工程与可维护性**：新增日常 `.github/workflows/ci.yml`（全 `v7` Node 24 Action）；将 `cloud/server.go` 按路由域拆分为 6 个模块文件；精简 `README.md` 已归档历史说明。

## 下载

- Windows 10/11 x64 安装包：`StockAI-4.1.0-Setup.exe`（附 `.sha256` 与 `.build.json`）。
- Linux amd64 静态二进制：`stockai-server-linux-amd64`、`stockai-hub-linux-amd64`（附 `.sha256` 与 `linux-amd64.build.json`）。
- 覆盖安装前请先从系统托盘完全退出旧版 `StockAI`。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.1.0) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v4.1.0/CHANGELOG.md) · [验收报告](https://github.com/EdgarLi-Xun/StockAI/blob/v4.1.0/docs/%E9%AA%8C%E6%94%B6%E6%8A%A5%E5%91%8A-Go%E4%B8%8EWails%E5%85%A8%E9%87%8F%E9%87%8D%E6%9E%84.md)
