# StockAI 3.2.30

2026-12-18 正式版。

## 本次更新

- 桌面启动时，本机服务与窗口同时准备。窗口先显示启动提示，服务就绪后再打开工作台。
- 没有升级记录时不再提前初始化升级状态。同一进程里不重复建库、验签，投影与账本一致时也不再整表重写。
- 首屏不再等待本机模型探测。已登录用户不再被凭据桥阻塞；未验证邮箱时，预取工作区设置返回 403 不再中断启动。
- 启动等待期间退出会直接清理并结束。自选最新价按一轮合并写入，最近日 K 按证券走时间索引读取。后台采集、备份和版本检查错峰启动。

## 下载

- Windows 10/11 x64 安装包 `StockAI-3.2.30-Setup.exe`。
- 独立 Web 部署包 `StockAI-3.2.30-Public.zip` 和独立同步 Hub 部署包 `StockAI-3.2.30-Hub.zip`。
- 每个包附同名 `.sha256`。安装包另附构建元数据，两个 ZIP 内含逐文件校验清单。
- 已安装的桌面版可在「同步与版本 → 关于与升级」检查本版。Web 和 Hub 通过各自的部署流程更新。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v3.2.30) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v3.2.30/CHANGELOG.md) · [桌面指南](https://github.com/EdgarLi-Xun/StockAI/blob/v3.2.30/docs/Windows-EXE%E4%BD%BF%E7%94%A8%E8%AF%B4%E6%98%8E.md)
