# StockAI 4.1.1

2026-12-21 维护更新正式版。

## 本次更新

- **旧版工作区可启动**：从 Python 3.2 覆盖升级后，Go 桌面端按旧版字段顺序校验注销、研究与离线切换锚点签名，避免启动时误判为签名无效。
- **升级状态密钥兼容**：打开既有升级记录时优先使用 Python 版最低编号主密钥；若目录已由 Go 4.x 派生密钥写入，再回退尝试派生密钥。
- **桌面窗口可登录**：认证相关响应每次最多下发一条 `Set-Cookie`，避免 Wails 在 Windows 上将多条 Cookie 拼接后导致桌面登录提示「请刷新页面后重试」。登录成功后会再刷新 CSRF。

## 下载

- Windows 10/11 x64 安装包：`StockAI-4.1.1-Setup.exe`（附 `.sha256` 与 `.build.json`）。
- Linux amd64 静态二进制：`stockai-server-linux-amd64`、`stockai-hub-linux-amd64`（附 `.sha256` 与 `linux-amd64.build.json`）。
- 覆盖安装前请先从系统托盘完全退出旧版 `StockAI`。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v4.1.1) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v4.1.1/CHANGELOG.md) · [验收报告](https://github.com/EdgarLi-Xun/StockAI/blob/v4.1.1/docs/%E9%AA%8C%E6%94%B6%E6%8A%A5%E5%91%8A-Go%E4%B8%8EWails%E5%85%A8%E9%87%8F%E9%87%8D%E6%9E%84.md)
