# StockAI 4.0.1

2026-12-19 维护更新正式版。

## 本次更新

- **覆盖安装自动清理旧版残留**：Windows 安装脚本新增 `[InstallDelete]`，直接覆盖安装时自动清除旧版 Python/PySide6 遗留的 `{app}\_internal` 目录（约 `445 MiB`）与历次构建留下的 `{app}\frontend\dist-public\assets` 过期静态分片，不触碰 `%LOCALAPPDATA%\StockAI\workspace` 用户数据。
- **CI 工具链升级**：GitHub Release 工作流将 `actions/checkout`、`actions/setup-go`、`actions/setup-node` 升级至 `v7`（原生 Node.js 24 运行时），消除 Node.js 20 弃用告警。

## 下载

- Windows 10/11 x64 安装包：`StockAI-4.0.1-Setup.exe`（附 `.sha256` 与 `.build.json`）。
- Linux amd64 静态二进制：`stockai-server-linux-amd64`、`stockai-hub-linux-amd64`（附 `.sha256` 与 `linux-amd64.build.json`）。
- 覆盖安装前请先从系统托盘完全退出旧版 `StockAI`。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.0.1) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v4.0.1/CHANGELOG.md) · [验收报告](https://github.com/EdgarLi-Xun/StockAI/blob/v4.0.1/docs/%E9%AA%8C%E6%94%B6%E6%8A%A5%E5%91%8A-Go%E4%B8%8EWails%E5%85%A8%E9%87%8F%E9%87%8D%E6%9E%84.md)
