# StockAI Go 与 Wails 全量重构实施方案

| 项目 | 内容 |
| --- | --- |
| 日期 | 2026-12-18 |
| 代码基线 | `main` 分支 `v3.2.30`（`a050f1e`），完整保留现有 Python / Vue 源码作对照与验收基线 |
| 目标形态 | Go 后端（Desktop + Public/Cloud + Local + Hub 全量迁入）+ Wails v2 Windows 桌面壳 + 既有 Vue 3 前端 |
| 采集边界 | Go 原生实现主力公开 HTTP/JSON/PDF 数据源；强反爬或依赖 AKShare / `py_mini_racer` 的动作通过 JSON 子进程协议回退到可插拔 Python worker |
| 开发分支 | 直接在 `main` 分支按里程碑增量推进；旧 Python 实现在全量对等验收通过前保持可用且不删除 |
| 当前状态 | M0–M6 全部里程碑已完成并输出 [验收报告-Go与Wails全量重构.md](验收报告-Go与Wails全量重构.md)，待人工安装试用确认后决定旧 Python 代码去留 |

---

## 1. 背景与瓶颈量化

基于 `v3.2.25`–`v3.2.30` 打包与源码盘点，当前 Python + PySide6 形态在以下两类核心体验上遇到结构性天花板：

1. **Windows 安装包体积与内存占用**
   - 现有 `StockAI-3.2.25-Setup.exe` 体积 **143.35 MB**，安装解压后 **445.5 MB**（2,663 个文件，已完成 [bundle_slim.py](../scripts/bundle_slim.py) 裁减 234.6 MB 无用 Qt 组件后的下限）。
   - 纯前端编译产物加全部后端源码打包的 `Public.zip` 仅 **4.75 MB**。
   - 体积与常驻内存绝对大头来自 **PySide6 / Qt6 WebEngine（内嵌 Chromium）** 与 **Python 3.13 + `pandas` + `akshare` + `py_mini_racer`（内嵌 V8）**。
2. **冷启动速度、并发吞吐与回测性能**
   - 冷启动需同时拉起 Qt WebEngine 与 Python 解释器及上千个模块，受限于 DLL 加载与模块初始化成本。
   - Python GIL 导致单进程多线程下 CPU 密集任务（回测、规则扫描、JSON 快照序列化）与 HTTP 接口互相抢占。
   - 单次 `evaluate()` 串行执行 6 遍 `run_engine()`（全样本、样本内、样本外、3 档费用敏感性）及 3 遍 `buy_hold()`，均线计算复杂度为 $O(N \cdot \text{slow})$；且 [jobs.py](../backend/cloud/jobs.py) 中 CPU 回测实验与慢速 AI 推理共用硬编码的 2 个运行槽，互相排队阻塞。

---

## 2. 技术选型与架构原则

| 层次 | 方案选择 | 关键决策与依据 |
| --- | --- | --- |
| 前端界面 | 复用现有 `frontend/`（Vue 3 + TypeScript + Vite + ECharts） | 桌面、本机 Web 与公网多用户共用一套界面；M5 配合做 ECharts 按需导入与重视图懒加载 |
| 桌面外壳 | **Wails v2**（复用 Windows 系统 WebView2） | 不内嵌 Chromium；安装包预计从 143 MB 降至 ~10–18 MB；系统托盘、单实例 Named Pipe、Windows 凭据管理器（`advapi32`）、注册表自启均用 Go + `golang.org/x/sys/windows` 原生实现 |
| 后端语言与 HTTP | **Go 1.24+** + 标准库 `net/http`（或轻量路由 `chi`） | 编译秒级、单静态二进制、原生 goroutine 并发无 GIL、跨平台直接交叉编译 Linux 公网/Hub 二进制（`CGO_ENABLED=0`） |
| 数据库驱动 | `modernc.org/sqlite`（纯 Go SQLite，零 CGO） | Windows 开发与跨平台构建均无需 MSVC/MinGW；须在 M0 实测验证其内置 SQLite 版本满足 `wal_fixed`（`>= 3.51.3` 或官方修复回移版本），并注册自定义标量函数 `stockai_write_capability() -> 3` |
| 金融高精度计算 | `github.com/shopspring/decimal` | 显式封装 `ROUND_HALF_UP`、`ROUND_CEILING`、`ROUND_FLOOR`，与 Python `Decimal` 逐位对齐 |
| 密码学与备份 | 标准库 `crypto/aes`（GCM）/`hmac`/`sha256`/`ed25519` + `golang.org/x/crypto/argon2` + `filippo.io/age` | 原生内嵌 `age`（官方即为 Go 库），省去外部 `age.exe` 依赖，密文与现有 `.age`、Argon2id PHC、AES-GCM AAD 与 Ed25519 发布清单 100% 互通 |
| 行情与公告采集 | **Go 原生采集 + 可选 Python worker 回退** | 主力纯 HTTP/JSON/PDF 源用 Go 原生实现；复杂 JS 混淆/AKShare 源保留 JSON stdout 子进程协议，按配置按需回退到 Python worker，主安装包不再捆绑 Python / `pandas` / V8 |

---

## 3. 目标目录结构与模块映射

在仓库根目录新增 `go/` 目录，验收完成前保留 `backend/`、`desktop/`、`tests/` 不动：

```text
go/
├── go.mod                      # 单模块管理，支持 CGO_ENABLED=0 跨平台编译
├── cmd/
│   ├── stockai-desktop/        # Wails v2 Windows 桌面主程序（内嵌 stockai-cloud 本地服务）
│   ├── stockai-server/         # 服务端统一二进制（--mode cloud|local 及运维/备份/升级 CLI）
│   └── stockai-hub/            # 独立同步 Hub 二进制及 CLI
├── testdata/
│   └── golden/                 # M0 从 Python 导出的跨语言黄金测试向量（只读基线）
└── internal/
    ├── core/                   # 配置、时区（Asia/Shanghai）、canonical JSON、AES-GCM/HMAC/Ed25519/Argon2id/age
    ├── db/                     # SQLite 连接池（WAL 读并发 + 写串行池）、stockai_write_capability、全量 Schema & 迁移
    ├── engine/                 # 预算、手续费、价格规则、模拟撮合、确定性回测 & buy_hold 并发引擎、交易状态、报告事实
    ├── collectors/             # Go 原生行情/公告/PDF 采集器 + 可插拔 Python worker 回退调度器
    ├── ai/                     # Ollama / OpenAI 兼容客户端、定性输出校验、三轮助手查证与提案编排
    ├── sync/                   # 加密同步协议、WebDAV / Hub 传输、冲突与游标恢复
    ├── upgrades/               # Ed25519 多签发布清单校验、防回放/防降级、升级事务与回滚状态机
    ├── cloud/                  # 公网/桌面 166 路由、认证/CSRF/限流、研究工作台、提醒、实验、拆槽任务调度、SMTP 队列
    ├── local/                  # 原本地模式 49 路由（对等迁移 backend/app.py）
    ├── hub/                    # Hub 14 路由 + 权威链校验与恢复
    └── desktop/                # Windows 原生集成（Credential Manager、自启、Named Pipe 单实例、托盘菜单、升级交接）
```

### 既有 Python 模块全量映射（共 229 条 HTTP 路由）

| 既有入口 | 路由数 | Go 目标包 | 兼容范围 |
| --- | --- | --- | --- |
| `backend/hub/app.py`、`cli.py` | 14 | `internal/hub` + `cmd/stockai-hub` | 空间/设备/授权/密文对象与权威链 `authority.jsonl` / `head.json` |
| `backend/public_app.py` | 87 | `internal/cloud` | 身份认证、Cookie/CSRF、模型配置、个人自选/报告/模拟交易/回测、同步、管理员接口 |
| `backend/cloud/research_api.py` | 41 | `internal/cloud` | 数据就绪度、条件提醒、研究日志、组合风险、课题实验、AI 助手对话与手动应用提案 |
| `backend/cloud/system_api.py` | 38 | `internal/cloud` | 任务中心、同步配置与诊断、受控升级与回滚、桌面模式配置 |
| `backend/app.py`、`run.py` | 49 | `internal/local` | 原本地模式 2.0.0 全量接口、旧 `stockai.sqlite3`、本地角色鉴权与 LAN 访问控制 |
| `desktop/*.py`、`stockai_desktop.py` | — | `internal/desktop` + `cmd/stockai-desktop` | 托盘、单实例 IPC、外链拦截、下载保存、凭据管理器、开机自启、远程模式、升级交接、CLI 分派 |

---

## 4. 跨语言兼容性硬约束

重构后须无缝读取现有 `v3.2.30` 数据目录、加密备份、同步密文与发布签名，以下边界作为强验收基线：

1. **SQLite 约束**
   - 所有连接强制启用 `PRAGMA foreign_keys=ON`、`PRAGMA busy_timeout=15000`（本地模式 `30000`），公网/桌面模式启用 `PRAGMA secure_delete=ON`。
   - 每个连接注册标量函数 `stockai_write_capability() -> 3`，检查 `cloud_meta.minimum_write_capability > 3` 时拒绝写入。
   - 公网非开发模式必须校验内置 SQLite 版本满足 `wal_fixed`（`>= 3.51.3`、`3.50.7` 或 `3.44.6`）。
   - 保持现有表结构、复合外键、唯一索引、触发器及 `research-authority.sqlite3` / `research-head.json` 控制目录语义一致。
2. **`canonical()` 规范化 JSON 与密码学互通**
   - 精确复刻 Python `json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False)`，重点对齐 UTF-8 直出（不转义 HTML 字符 `<`、`>`、`&`！注意 Go `encoding/json` 默认 `SetEscapeHTML(true)`，必须显式关闭）、键按 Unicode 码点排序、拒绝 NaN/Inf、以及整数与浮点格式一致性。
   - **AES-GCM**：`Keyring.seal/open` 的 AAD `json_text([site, user, resource, purpose, version])` 与 `sync.protocol` 的 AAD `canonical(header)` 须与 Python 互相加解密通过。
   - **HMAC-SHA256**：控制签名带前缀 `stockai-control\0`，Hub 权威链与锚点签名与 Python 逐字节一致。
   - **Argon2id**：PHC 格式 `$argon2id$v=19$m=65536,t=2,p=2$...` 与 `argon2-cffi` 互验通过。
   - **Ed25519 与 `age`**：发布清单多签验签（`stockai-root/1`、`stockai-release/1`）与 `.age` 备份文件均须双向互通。
3. **回测与模拟交易确定性**
   - 逐日成交价（滑点 + `tick` 向不利方向取整）、涨跌停限价（`ROUND_HALF_UP`）、T+1 结算、分红送转调整、含费预算与 `data_hash`（SHA-256）须与 Python 基线逐字段一致，确保既有历史快照 `reproduce` 验证为 `identical: true`。
4. **AI 定性校验与取消机制**
   - [backend/ai.py](../backend/ai.py) 中含负向前后查找正则 `(?<![A-Za-z])ST(?![A-Za-z])`（Go 标准 `regexp` RE2 不支持 lookaround），需改写为等价的字符边界扫描逻辑并用相同正反用例验证。
   - AI 模型调用与采集子进程统一绑定 `context.Context`，任务取消即时中止上游请求，替代原有裸 socket 强制关闭。

---

## 5. 采集层混合架构与并发优化设计

### 5.1 采集动作分级（Go 原生 vs Python 回退）

| 类别 | 覆盖动作 | 实现方式 |
| --- | --- | --- |
| **Go 原生优先（零 Python 依赖）** | `sse_suspensions`（上交所停复牌）、`announcements`（巨潮公告 + PDF 文本抽取）、`macro_cpi_bls`（美国 BLS CPI）、`domestic_metals`（新浪期货 `hq.sinajs.cn`）、`daily` / `minute` / `etf_names` / `fund_nav` / `fundamentals`（东方财富 JSON 接口）、`daily_backup` / `calendar`（新浪日线与交易日历）、`master_sh` / `master_sz` / `delist_sh` / `delist_sz`（沪深交易所公开清单）、`sge`（上海黄金交易所日行情） | Go `net/http` + `context` 超时控制 + 纯 Go PDF 文本解析，隔离单源异常并保留来源 URL 与缺口标记 |
| **可选 Python 回退** | `financials`（同花顺财务，涉及 JS 混淆）、`international_metals`、`macro_cpi`、`macro_pmi`，以及未来上游临时加反爬的任意动作 | 沿用 `[worker, action, args_json] -> stdout JSON` 协议；若未配置或本机未安装 Python，则优雅降级为 `unavailable` 并提示缺口，绝不阻塞主流程或拖大基础安装包 |

### 5.2 并发调度与回测加速

- **拆槽调度**：将个人任务队列拆为两类独立并发池：
  - **CPU 计算池**（`experiment` 等纯计算任务）：按可用 CPU 核数（默认 `min(NumCPU, 4)`，可配置）并发执行，不阻塞 AI 任务；
  - **AI 推理池**（`standard` / `closing` / `full` / `supplement` / `assistant` / `profile_test`）：保持可配置的站级与单用户并发配额，避免挤爆模型服务或本地 Ollama 显存。
- **回测算法与并发**：
  - 均线从切片重算 $O(N \cdot \text{slow})$ 改为维护滑动窗口总和 $O(N)$；
  - 单次实验中的 6 路 `run_engine` + 3 路 `buy_hold` 通过 goroutine 并行计算并按确定性顺序汇总；
  - SQLite 读查询与写事务解耦：WAL 模式下多个读连接并发，写事务经单写连接队列序列化，减少 `SQLITE_BUSY` 竞争。

---

## 6. 分阶段里程碑与验收标准

| 里程碑 | 核心交付 | 验证与通过门槛 |
| --- | --- | --- |
| **M0：环境与基线** | 安装 Go 1.24+ 与 Wails CLI；初始化 `go/` 模块骨架；实测 `modernc.org/sqlite` 内置 SQLite 版本满足 `wal_fixed`；从 Python 导出跨语言黄金测试向量到 `go/testdata/golden/` | `go test ./...` 通过；黄金向量覆盖 `canonical`、AES-GCM、HMAC、Argon2id、Ed25519、`age`、回测与 `buy_hold` 快照 |
| **M1：`core` + `db` + `engine`** | 完成密码学、SQLite 连接池/全量 Schema/迁移、预算/手续费/价格规则/模拟交易/回测与 `buy_hold` 并发引擎 | 全部黄金向量逐字节、逐字段通过；输出 5,000 根 K 线回测 Python vs Go 耗时对比基准 |
| **M2：`stockai-hub`** | 完成 Hub 14 路由、控制链签名校验/恢复与 CLI | 启动 Go Hub 二进制，通过与 Python 同等口径的 Hub 黑盒接口、限流、撤销与防回滚回归测试 |
| **M3：`collectors`** | 完成 Go 原生主力数据源采集器、OHLCV/时区/缺口规范化及可插拔 Python worker 回退机制 | 覆盖离线单测、超时取消、缺口降级，以及“无 Python”与“带 Python 回退”双模式验证 |
| **M4：`stockai-cloud` + `stockai-local`** | 迁入全部 215 条 HTTP 路由、身份认证/CSRF、研究工作台、AI 助手三轮查证、同步引擎、升级事务、拆槽任务队列与 SMTP 发信 | 同一套黑盒 HTTP 测试集对接 Go 后端跑通核心功能、权限隔离、加密备份恢复与 20 用户并发压测 |
| **M5：`stockai-desktop` + 前端优化** | Wails v2 桌面壳内嵌本地服务，补齐托盘、单实例、外链、下载、凭据管理器、自启、远程模式与升级交接；同步实施 Vue 3 前端 ECharts 按需加载与重页面懒加载 | 前端两套构建通过；桌面 smoke test、托盘、凭据自动填充与浏览器共享工作区实测通过 |
| **M6：打包与全面验收** | Inno Setup 6 打包 Windows Setup EXE；交叉编译 Linux 公网与 Hub 二进制及精简 Docker 镜像；输出体积、内存、冷启动、并发与回测对比验收报告 | 全部回归测试与发行包完整性校验通过；经确认后再决定旧 Python 代码归档/清理 |

---

## 7. 风险与控制措施

1. **SQLite WAL-reset 版本要求**：M0 引入 `modernc.org/sqlite` 后立即实测 `sqlite_version()`。若当前最新纯 Go 驱动版本低于 `3.51.3`，第一时间回报并评估升级依赖版本或采用静态编译最新 SQLite 源码方案。
2. **JSON 浮点与键序差异**：Go `encoding/json` 默认转义 `<>&` 且对 `float64` 整值序列化为 `1` 而 Python 为 `1.0`。在 `internal/core` 实现专用 `CanonicalJSON` 工具，并通过 M0 黄金向量强制逐字节回归。
3. **Wails 与既有网页路由/Cookie 隔离**：桌面端必须继续通过本机回环 HTTP（`http://127.0.0.1:<port>`）加载页面，以保持“桌面窗口与系统浏览器共享同一后台、同一 Cookie/CSRF 安全模型、同一数据目录”的既有产品语义，不引入双套状态。
4. **回滚与零中断**：所有新代码收敛在 `go/` 及新增构建脚本内，M0–M5 期间不破坏既有 Python 运行与测试链路；任何阶段异常均可直接回退到 `v3.2.30` Python 基线。

---

## 8. 进度登记

| 里程碑 | 状态 | 备注 |
| --- | --- | --- |
| M0：环境与基线 | 已完成 | 本机 Go `1.25.1`（工具链自动启用 `1.26.0`）+ Wails CLI `v2.17.3` 就位；`modernc.org/sqlite v1.64.0` 实测内置 SQLite `3.54.1`（`wal_fixed=true`）；已导出并验证全部密码学/AI/回测黄金向量 |
| M1：`core` + `db` + `engine` | 已完成 | 已完成 `internal/core`（含跨进程 `ProcessLock`、`time`/邮箱校验、密码学套件）、`internal/db`（全量 5 套 Schema + 144 触发器 + WAL 读写连接池）、`internal/ai`（NFKC 定性校验）、`internal/engine`（预算/手续费/9 路并发回测与 `buy_hold`，5,000 根 K 线实测 `29.64 ms/op` vs Python `539.22 ms/op`；以及 `trading_status`、`simulation` 双模式撮合、`price_rules`、`analytics`、`report_facts`） |
| M2：`stockai-hub` | 已完成 | 已完成 `internal/hub` 全部 14 条 HTTP 路由、HMAC 权威链崩溃恢复/防篡改/防回滚校验、密文清理与 `cmd/stockai-hub` CLI；单二进制实测体积 Windows `10.43 MB` / Linux `10.33 MB`（`CGO_ENABLED=0` 静态交叉编译），全量黑盒与 CLI 冒烟通过 |
| M3：`collectors` | 已完成 | 已完成 `internal/collectors`（`normalize.go` 含内嵌 `tzdata` A/港/美股时区转换与 OHLCV 校验、`native.go` 纯 Go 主力公开源与 `dslipak/pdf` 前两页文本抽取、`spots.go` 东财批量最新价/美股择优/场外基金估值、`dispatcher.go` 原生与可插拔 Python worker 超时隔离调度、`service.go` 并发编排）；全离线 `httptest` 与双模式子进程回归测试全部通过 |
| M4：`stockai-cloud` + `stockai-local` | 已完成 | **M4a**：`internal/ai`、`internal/local`（49 路由）。**M4b**：`internal/sync`、`internal/upgrades`、`ErasureJournal`、`ResearchControl`、原生 `filippo.io/age` 加密备份恢复与 SMTP 队列。**M4c**：`internal/cloud` 全部 **166 条公网/桌面 HTTP 路由**（认证/CSRF/Origin/LAN 守卫、模型凭据、自选/行情、报告/模拟/回测、研究工作台/提醒/判断日志/实验/助手、同步与升级接口）、CPU/AI 拆槽并发任务调度器及 `cmd/stockai-server`（`--mode local/cloud/--desktop` + 离线 CLI `init`/`create-admin`/`status`/`backup`/`restore`/`rotate-key`）。全量 `go vet` 零告警、10 个 Go 包全通、20 并发用户压测（20 并发回测实验 + WAL 读写）`328.8 ms` 零错误完成；完整 215 路由静态单二进制体积 Windows `14.39 MB` / Linux `14.20 MB` |
| M5：`stockai-desktop` + 前端优化 | 已完成 | **前端优化**：`PublicApp.vue`/`App.vue` 异步拆包（`CoreApp`/`AppearanceSettings`/`MailSettings`/`IdeaPool`/`IdeaReview`/`SecurityWorkbench`）与 Vite `manualChunks`（`echarts-vendor`/`vue-vendor`/`icons-vendor`），`PublicApp` 首屏 JS 由 `245.8 KB` 降至 **`65.3 KB`**（-73.4%，gzip `22.07 KB`），`loginCredentials.ts` 兼容 Wails 原生凭据桥接；`npm run build`、`npm run build:public` 与全部 **111 项** `tests/frontend-*.test.mjs` 通过。**Wails v2 桌面端**：完成 `internal/desktop`（工作区自举+原生 `age` 密钥、纯 Go `advapi32` 凭据管理器、Windows Named Pipe 单实例、纯 Go 零 CGO 系统托盘、HKCU 开机自启、外链校验、远程站点模式与升级交接）与 `cmd/stockai-desktop`（Wails v2 `v2.17.3` WebView2 内嵌 `internal/cloud` 166 路由回环服务与进程内桥接）；全部 11 个 Go 包测试通过，`StockAI-desktop.exe` 单文件 GUI 二进制实测 **`18.62 MB`**，`--smoke-test` 全程冷启动+健康检查+优雅退出 **`1.09 s`** |
| M6：打包与全面验收 | 已完成 | 已新增 [scripts/build-go-windows.ps1](../scripts/build-go-windows.ps1)、[scripts/build-go-linux.ps1](../scripts/build-go-linux.ps1)、[deploy/go/](../deploy/go/) 容器编排及 `healthcheck` 子命令，并完成启动期临时堆回收优化（`debug.FreeOSMemory()`）。实测 `StockAI-3.2.30-Setup.exe` 安装包 **`8.06 MiB`**（对比 `v3.2.29` 的 `143.43 MiB` 下降 **94.4%**），解压目录 **`40` 文件 / `19.96 MiB`**（对比 `2,664` 文件 / `445.65 MiB` 下降 **95.5%**）；`StockAI.exe --tray` 冷启动 **`361 ms`**、常驻内存 **`31.09 MiB`**，`stockai-server` **`22.36 MiB`**，`stockai-hub` **`11.70 MiB`**；Linux 静态产物 `stockai-server` **`14.21 MiB`**、`stockai-hub` **`10.80 MiB`**；5,000 根 K 线回测 **`22.75 ms/op`**（23.7×）、20 并发压测 **`272.38 ms`** 零错误；Go 11 包与前端 111 项回归全通；详见 [验收报告-Go与Wails全量重构.md](验收报告-Go与Wails全量重构.md) |
