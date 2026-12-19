# StockAI Go + Wails 全量重构验收报告

| 项目 | 内容 |
| --- | --- |
| 验收日期 | 2026-12-18（Asia/Shanghai） |
| 代码版本 | `v3.2.30`（Go + Wails v2 + Vue 3，基线 `main`） |
| 测试环境 | Windows 11 x64，12th Gen Intel Core i9-12900HK，Go `1.25.1`（工具链 `1.26.0`），Wails `v2.17.3`，Inno Setup `6.7.3` |
| 验收范围 | M0–M6 全里程碑：桌面端、公网/Cloud、本地旧版兼容、同步 Hub、采集层混合架构、前端拆包与 Windows/Linux 发布打包 |
| 旧代码状态 | `backend/`、`desktop/`、`tests/` 完整保留未删除，待人工安装试用确认后再决定归档或清理 |

---

## 1. 核心目标达成与量化对比

本轮重构聚焦两大核心目标：**大幅压缩 Windows 安装包体积与常驻内存**，以及**消除 Python GIL 瓶颈、提升高并发与回测计算性能**。同机实测结果如下：

| 指标维度 | Python + PySide6 基线（`v3.2.29` / `v3.2.30`） | Go + Wails v2 重构版（`v3.2.30`） | 对比变化 |
| --- | --- | --- | --- |
| **Windows 安装包体积**（Inno Setup `lzma2/ultra`） | `143.43 MiB`（`150,395,038 B`） | **`8.06 MiB`**（`8,450,287 B`） | **下降 94.4%（缩小 17.8×）** |
| **安装后程序目录体积** | `445.65 MiB`（`467,299,635 B`，已含裁减） | **`19.96 MiB`**（`20,934,288 B`） | **下降 95.5%（缩小 22.3×）** |
| **安装目录文件数量** | `2,664` 个文件 | **`40` 个文件** | **减少 98.5%** |
| **桌面主程序体积** | PyInstaller 目录 + Qt6 WebEngine + Python + V8 | `StockAI.exe` 单文件 **`18.62 MiB`**（`19,526,144 B`） | 零 Python / Qt / V8 / 外部 `age.exe` |
| **桌面后台冷启动（至 `/api/health` 200）** | 需拉起 Python 解释器及上千模块 + Qt WebEngine | 既有工作区 **`361 ms`**；全新工作区自举+自检+退出 **`1.12 s`** | 亚秒级服务就绪 |
| **桌面后台常驻内存（`StockAI.exe --tray`）** | （本机沙箱未实测旧版 Qt GUI 进程，不作估算填表） | WorkingSet **`31.09 MiB`** / Private **`57.89 MiB`** | 复用系统 WebView2，无内嵌 Chromium |
| **公网服务端常驻内存（`stockai-server --mode cloud`）** | — | WorkingSet **`22.36 MiB`** / Private **`57.36 MiB`**，启动 **`330 ms`** | 单静态二进制无解释器开销 |
| **同步 Hub 常驻内存（`stockai-hub serve`）** | — | WorkingSet **`11.70 MiB`** / Private **`46.78 MiB`**，启动 **`344 ms`** | 极低常驻资源占用 |
| **5,000 根 K 线 9 路回测 + `buy_hold`** | `539.22 ms/op`（串行 + $O(N \cdot \text{slow})$ 均线） | **`22.75 ms/op`**（滑动窗口 $O(N)$ + 9 路 goroutine 并行） | **提速 23.7×**，黄金向量逐字段一致 |
| **20 用户高并发综合压测**（WAL 读写 + 20 路回测） | GIL + 2 槽共享排队 | **`272.38 ms`**（0 错误，0 `SQLITE_BUSY`） | CPU 池与 AI 池解耦，无 GIL 争用 |
| **前端首屏主包体积**（`PublicApp-*.js` / `.css`） | JS `245.8 KB` / CSS `26.4 KB` | JS **`65.27 KiB`**（gzip `22.07 KB`）/ CSS **`11.79 KiB`** | **JS 降 73.4% / CSS 降 55.3%** |
| **Linux amd64 静态服务端二进制** | Python 3.13 + 自编译 SQLite + 外部 `age` 容器 | `stockai-server` **`14.21 MiB`** / `stockai-hub` **`10.80 MiB`** | `CGO_ENABLED=0` 零外部依赖 |

> 说明：Windows 基线体积与文件数取自本机既有打包清单 [StockAI-3.2.29-Setup.exe.build.json](../dist/StockAI-3.2.29-Setup.exe.build.json)（已包含 `scripts/bundle_slim.py` 裁减 1,246 文件 / 234.62 MiB 后的下限）；Python 回测基线为 M1 同机实测值 `539.22 ms/op`；新版启动耗时与内存数据均为 `v3.2.30` 最终构建产物在本机隔离目录直接实测得到。

---

## 2. 发布产物与完整性校验

所有构建脚本已纳入仓库，实际编译产物生成于独立临时目录（未向 Git 提交大体积二进制）：

### 2.1 新增构建与部署文件

- Windows 构建与打包脚本：[scripts/build-go-windows.ps1](../scripts/build-go-windows.ps1)（复用既有 [scripts/desktop.iss](../scripts/desktop.iss) 与相同 `AppId={{7C4E9A2B-1D58-4E0F-9B33-6A8F0C2D5E17}`，支持原地覆盖升级且不触碰 `%LOCALAPPDATA%\StockAI\workspace`）
- Windows 应用图标资源：[go/cmd/stockai-desktop/icons/StockAI.ico](../go/cmd/stockai-desktop/icons/StockAI.ico)
- Linux 静态交叉编译脚本：[scripts/build-go-linux.ps1](../scripts/build-go-linux.ps1)
- Go 精简容器部署配置：[deploy/go/Dockerfile.server](../deploy/go/Dockerfile.server)、[deploy/go/Dockerfile.hub](../deploy/go/Dockerfile.hub)、[deploy/go/compose.yml](../deploy/go/compose.yml)、[deploy/go/README.md](../deploy/go/README.md)

### 2.2 本次实测构建产物清单（`v3.2.30`）

| 产物文件 | 目标平台 | 精确大小 | SHA-256 |
| --- | --- | --- | --- |
| `StockAI-3.2.30-Setup.exe` | Windows x64（Inno Setup 6.7.3） | `8,450,287 B`（`8.06 MiB`） | `91a54c511f94e20e2f09256d2f2439921ec87734ba1c6593e53569f161b17161` |
| `stage/StockAI/StockAI.exe` | Windows x64 GUI（Wails v2） | `19,526,144 B`（`18.62 MiB`） | 随打包清单校验 |
| `stockai-server-linux-amd64` | Linux amd64 静态二进制 | `14,897,314 B`（`14.21 MiB`） | `f2cac1f2d0d8707111567236bf2e575b5e4fdfd9b5270d1a321121a01241e405` |
| `stockai-hub-linux-amd64` | Linux amd64 静态二进制 | `11,325,602 B`（`10.80 MiB`） | `f2dd83a06fe90ca1d30956f26cc0e346d222cb568dcff14cd1bb350db5ac038b` |

> 发布目录清理核查：`stage/StockAI/` 共 40 个文件（`StockAI.exe` + `frontend/dist-public/` 35 文件 + `config/` 3 文件 + `docs/Windows-EXE使用说明.md`），`personal_data_included=false`，不含任何账号、密钥、SQLite 数据库或 Python/Qt/V8 运行时。

---

## 3. 全量功能与跨语言兼容性验证

### 3.1 架构与路由覆盖（共 229 条 HTTP 路由）

| 子系统 | Go 目标包 / 入口 | 路由数 | 验收情况 |
| --- | --- | --- | --- |
| 公网 / 桌面研究后端 | `go/internal/cloud` + `cmd/stockai-server` / `cmd/stockai-desktop` | **166** | 全部注册（`TestCloudServerAll166RoutesRegistered`），覆盖认证/CSRF/Origin/LAN 守卫、模型配置、自选/行情、报告、模拟交易、回测、研究工作台/提醒/判断日志/实验/AI 助手、同步、受控升级、拆槽队列与 SMTP |
| 原本地模式 2.0.0 | `go/internal/local` + `cmd/stockai-server --mode local` | **49** | 全部迁移并与旧 `stockai.sqlite3`、本地角色鉴权及 LAN 访问控制对齐 |
| 独立同步 Hub | `go/internal/hub` + `cmd/stockai-hub` | **14** | 全部迁移，覆盖空间/设备/授权/密文对象、HMAC 权威链崩溃恢复/防篡改/防回滚与 CLI |

### 3.2 跨语言兼容硬约束核查

- **SQLite 内核与安全策略**：`modernc.org/sqlite v1.64.0` 实测内置 SQLite **`3.54.1`**（满足 `wal_fixed`），全连接强制 `foreign_keys=ON`、`busy_timeout`、`secure_delete=ON`（Cloud/Desktop），注册自定义标量函数 `stockai_write_capability() -> 3`，保留全部 5 套 Schema 与 144 个触发器，采用 WAL 并发读池 + 串行写连接池消除 `SQLITE_BUSY`。
- **密码学与规范化 JSON 双向互通**：`CanonicalJSON`（关闭 HTML 转义、Unicode 码点键序、拒绝 NaN/Inf）、AES-GCM AAD、HMAC-SHA256 控制签名、Argon2id PHC、Ed25519 多签发布清单（`stockai-root/1`、`stockai-release/1`）与原生 `filippo.io/age` 加密备份/恢复全部通过 M0 从 Python 导出的黄金向量回归。
- **采集层混合架构**：主力公开 HTTP/JSON/PDF 数据源均以纯 Go 原生实现（内置 `tzdata` 沪深/港/美股时区转换与 `dslipak/pdf` 公告抽取），复杂反爬或 AKShare 源支持通过 `[worker, action, args_json] -> stdout JSON` 可选回退外部 Python worker；无 Python 时优雅降级为 `unavailable` 缺口标记，不阻塞主流程。
- **桌面原生集成**：纯 Go 零 CGO 实现 Windows Credential Manager（`advapi32.dll`，与 Python `StockAI/Login/<sha256>` 目标名及 UTF-16-LE 编码兼容，M5 已在沙箱外实测 `CredWriteW`/`CredReadW`/`CredDeleteW` 通过）、Named Pipe 单实例、系统托盘、`HKCU\...\Run\StockAI` 开机自启、外链拦截、远程 HTTPS 模式与升级交接；桌面窗口与系统浏览器共享同一本机回环 HTTP 后台、会话与数据目录。

### 3.3 最终自动化回归结果

| 检查项 | 命令 | 结果 |
| --- | --- | --- |
| Go 静态检查 | `go vet ./...`（`CGO_ENABLED=0`） | **通过**（0 告警） |
| Go 全量单元测试与集成测试 | `go test -count=1 ./...` | **11 / 11 包全部通过**（`ai`、`cloud`、`collectors`、`core`、`db`、`desktop`、`engine`、`hub`、`local`、`sync`、`upgrades`） |
| Go 5,000 根 K 线回测基准 | `go test '-bench=.' -benchmem '-run=^$' ./internal/engine` | **通过**，`22.75 ms/op`（45 次迭代） |
| Go 20 并发用户压测 | `go test -v -count=1 -run Concurrent ./internal/cloud` | **通过**，`272.38 ms`，0 错误 |
| 前端单元测试 | `node --test tests/frontend-*.test.mjs` | **111 / 111 通过**（`1.45 s`，0 失败） |
| 独立目录搬移冒烟测试 | `stage\StockAI\StockAI.exe --smoke-test`（独立工作目录与隔离数据目录） | **通过**，`ExitCode=0`，`1,120 ms`，`edition=desktop-local`，`sqlite=3.54.1`，`routes=166` |
| 服务端与 Hub 健康探测子命令 | `stockai-server healthcheck` / `stockai-hub healthcheck` + `GET /` 静态资产校验 | **通过**，退出码均为 `0`，确认输出真实 Vue 3 构建资产 |

---

## 4. 未执行检查与后续人工确认项

为保证验收结论客观准确，以下项目在当前受限自动化环境中**未执行**，需在后续对应环境中补充验证：

1. **Docker 镜像实际构建与容器运行**：当前 Windows 开发机未安装 Docker CLI / Daemon，因此未执行 `docker compose -f deploy/go/compose.yml build` 及容器内启动验证；已核对 Dockerfile 多阶段路径、环境变量、非 root 用户 `10001:10001`、卷挂载与内置 `healthcheck` 命令，待具备 Docker 的主机执行实测。
2. **Windows 安装向导与桌面 GUI 人工交互验收**：已生成真实 `StockAI-3.2.30-Setup.exe` 并完成搬移目录 `--smoke-test` 与 `--tray` 后台实测，但未执行双击安装向导覆盖安装，也未对 WebView2 可视化窗口渲染、托盘右键菜单点击、凭据管理器登录弹窗自动填充、外链拦截及真实在线行情/AI 模型/SMTP 联调做交互点击验收。
3. **跨机器洁净环境验证**：本次打包与冒烟均在本开发机完成，尚未在另一台未安装开发工具的 Windows 10/11 洁净机器上验证 WebView2 运行时与首次安装流程。
4. **旧 Python 代码归档/清理决策**：现有 `backend/`、`desktop/`、`tests/` 与 `scripts/package-exe.py` 均完好保留。建议先使用本次构建的 `StockAI-3.2.30-Setup.exe` 完成日常研究流程与数据目录兼容性人工验收后，再决定归档或移除旧 Python 代码。
