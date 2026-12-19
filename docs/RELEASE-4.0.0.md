# StockAI 4.0.0

2026-12-19 重大架构升级正式版（Go + Wails v2 全量重构）。

## 核心变化

- **架构全量迁入 Go + Wails v2**：完整迁移桌面端、公网多用户服务（166 路由）、本地旧版兼容模式（49 路由）与独立同步 Hub（14 路由），共 229 条 HTTP 路由，彻底移除 Python 解释器、PySide6 / Qt6 WebEngine、pandas、V8 及外部 `age.exe` 依赖。
- **体积与内存大幅瘦身**：Windows 安装包由 `143.43 MiB` 降至约 **`8.06 MiB`**（-94.4%），安装目录由 `445.65 MiB` / `2,664` 文件降至约 **`19.96 MiB`** / **`40` 文件**（-95.5%）；桌面后台冷启动约 `361 ms`，常驻内存约 `31 MiB`，复用系统 WebView2 渲染。
- **并发与回测显著提速**：消除 Python GIL，CPU 回测池与 AI 推理池解耦，SQLite 采用 WAL 并发读池 + 串行写连接池（内置 `modernc.org/sqlite` `3.54.1`）；5,000 根 K 线 9 路回测由 `539.22 ms/op` 提速至 `22.75 ms/op`（**23.7×**），20 用户并发压测 `272 ms` 零错误。
- **前端首屏按需拆包**：Vue 3 异步组件与 Vendor 拆包优化，`PublicApp` 首屏主包由 `245.8 KB` 降至 `65.3 KiB`（-73.4%）。
- **无痛升级与旧版归档**：内置 `--upgrade-probe` 与 `--replace-instance` 协议兼容，已安装的 `v3.2.x` 桌面版可直接覆盖或应用内升级并无损继承 `%LOCALAPPDATA%\StockAI\workspace` 数据、凭据与备份密文；旧 Python 代码已永久归档至 Git 标签 `archive/python-v3.2.30`。

## 下载

- Windows 10/11 x64 安装包：`StockAI-4.0.0-Setup.exe`（附 `.sha256` 与 `.build.json`）。
- Linux amd64 静态二进制：`stockai-server-linux-amd64`、`stockai-hub-linux-amd64`（附 `.sha256` 与 `linux-amd64.build.json`），零 Python / gcc / 外部 `age` 依赖。
- 已安装的 `v3.2.x` 桌面版可在「同步与版本 → 关于与升级」检查并更新至 `4.0.0`，或直接下载安装包覆盖安装。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.0.0) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v4.0.0/CHANGELOG.md) · [验收报告](https://github.com/EdgarLi-Xun/StockAI/blob/v4.0.0/docs/%E9%AA%8C%E6%94%B6%E6%8A%A5%E5%91%8A-Go%E4%B8%8EWails%E5%85%A8%E9%87%8F%E9%87%8D%E6%9E%84.md)
