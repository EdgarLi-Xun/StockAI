# StockAI Go 精简服务端与同步 Hub 部署说明

本目录提供独立、零 Python 依赖的 Go 单二进制容器部署配置，与既有 `v3.2.x` 数据卷、环境变量、端口及密码学协议完全兼容（旧 Python 版部署配置已归档于 Git 标签 `archive/python-v3.2.30`）。

## 核心优势

- **零 Python / gcc / SQLite 编译步骤**：`stockai-server` 与 `stockai-hub` 为 `CGO_ENABLED=0` 静态二进制，内嵌 `modernc.org/sqlite`（SQLite `3.54.1`，满足 `wal_fixed`）与原生 `filippo.io/age` 备份加密。
- **极简运行镜像**：运行阶段基于 `alpine:3.21`（仅补装 `ca-certificates` 与 `tzdata`，非 root 用户 `10001:10001`），无需 `python:3.13-slim`、`pip` 或外部 `age` 工具。
- **内置健康探测**：通过 `stockai-server healthcheck --port 8766` 与 `stockai-hub healthcheck --port 8770` 执行 HTTP 健康探测，自动按 `STOCKAI_PUBLIC_URL` 附带 `Host` 头。
- **平滑接管旧数据卷**：数据路径（`/var/lib/stockai/live`、`/var/lib/stockai-erasures`、`/run/stockai/keys.json`、`/var/lib/stockai-hub/live`、`/var/lib/stockai-hub-control`）与既有 Python 部署一致。

## 构建与启动

### 1. 公网 Cloud 服务（默认）

先按 [.env.server.example](.env.server.example) 准备 `deploy/go/.env`，随后执行：

```bash
docker compose -f deploy/go/compose.yml build app
docker compose -f deploy/go/compose.yml run --rm app init --email admin@example.com
docker compose -f deploy/go/compose.yml up -d app caddy
```

### 2. 同步 Hub 服务（`--profile hub`）

先按 [.env.hub.example](.env.hub.example) 准备 `deploy/go/.env.hub`，随后执行：

```bash
docker compose -f deploy/go/compose.yml --profile hub build hub
docker compose -f deploy/go/compose.yml --profile hub run --rm hub create-user --email user@example.com
docker compose -f deploy/go/compose.yml --profile hub up -d hub
```

### 3. 常用离线运维命令

```bash
# 查看 Cloud 服务状态（数据目录、SQLite 版本、用户与研究任务统计）
docker compose -f deploy/go/compose.yml run --rm app status

# 执行加密备份（内置 filippo.io/age，无需外部 age 二进制）
docker compose -f deploy/go/compose.yml run --rm app backup

# 轮换主密钥
docker compose -f deploy/go/compose.yml run --rm app rotate-key

# 查看 Hub 状态
docker compose -f deploy/go/compose.yml --profile hub run --rm hub status
```

## 裸机静态二进制发布（无 Docker）

在 Windows 开发机上交叉编译 Linux amd64 静态二进制：

```powershell
powershell -ExecutionPolicy Bypass -File scripts\build-go-linux.ps1
```

产物输出到 `.tmp\go-linux\`，包含 `stockai-server-linux-amd64`、`stockai-hub-linux-amd64` 及 `.sha256` 校验文件，可直接上传到任意 Linux x64 主机运行。
