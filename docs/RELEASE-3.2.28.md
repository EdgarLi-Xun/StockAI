# StockAI 3.2.28

2026-12-15 正式版。

## 本次更新

- 桌面端可将本机 OpenAI 兼容服务（如 Strata）设为个人模型。只接受环回地址上的 `/v1`，模型标识用服务返回的 id；服务未启用密钥时可不填 API Key。
- 新增按需导入初版 43 项研究清单：只补充尚未关注的证券，不覆盖已有分组、置顶和持仓。
- 港美股、场外基金等非 A 股证券标记为独立观察，不参与普通模拟候选；无日线时展示已存档的观察报价，报告新增「辅助市场观察」。
- 报告补充样本外回测收益、官方公告归档和模拟交易档案。
- 桌面版可配置本机 Ollama 地址并检测服务与已装模型；本机推理前检查 GPU 显存，不足 2GB 时改用规则型报告。
- 桌面版支持登录 Windows 时在托盘自动启动（安装选项或托盘菜单开关），保证 08:00/16:00/周日研究计划按时运行；安装版新增 `--cli` 离线备份、恢复与维护入口。
- 外观设置新增四种底色风格与紧凑密度，继续精修各页面视觉细节。

## 下载

- Windows 10/11 x64 安装包 `StockAI-3.2.28-Setup.exe`。
- 独立 Web 部署包 `StockAI-3.2.28-Public.zip` 和独立同步 Hub 部署包 `StockAI-3.2.28-Hub.zip`。
- 每个包附同名 `.sha256`。安装包另附构建元数据，两个 ZIP 内含逐文件校验清单。
- 已安装的桌面版可在「同步与版本 → 关于与升级」检查本版。Web 和 Hub 通过各自的部署流程更新。

[下载本版](https://github.com/EdgarLi-Xun/StockAI/releases/tag/v3.2.28) · [更新记录](https://github.com/EdgarLi-Xun/StockAI/blob/v3.2.28/CHANGELOG.md) · [桌面指南](https://github.com/EdgarLi-Xun/StockAI/blob/v3.2.28/docs/Windows-EXE%E4%BD%BF%E7%94%A8%E8%AF%B4%E6%98%8E.md)
