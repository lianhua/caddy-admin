# caddy-admin

一个轻量的 Caddyfile 网页管理工具：在浏览器里读取、编辑、校验、备份、保存 Caddy 配置，并重载或重启 Caddy。服务端用 Go 标准库写成，单个静态二进制，无第三方运行时依赖。

- 默认端口：**8760**
- 支持两种安装形态：宿主机 **systemd** 管理的 Caddy，或 **Docker** 容器里的 Caddy
- 镜像：多架构 `linux/amd64`、`linux/arm64`、`linux/arm/v7`

## 功能

- 带行号的 Caddyfile 编辑器，改动后自动标脏、显示差异对比
- 保存前用 `caddy validate` 校验，通过才写盘（校验失败不会破坏现有配置）
- 备份 / 恢复：每次保存前自动留备份，可在界面里查看和回滚
- 重载 / 重启：systemd 走 `systemctl`（reload 不支持时自动回退 restart），Docker 走 Engine API（reload = USR1 信号）
- 常用预设：静态站、SPA、反代、负载均衡、HTTPS、Basic Auth、IP 白名单、安全头、CORS、压缩、缓存、日志、404 等；支持自定义预设
- Basic Auth 辅助：调用 `caddy hash-password` 生成 bcrypt 哈希
- 端口监听列表：列出机器上/容器映射的监听端口，并标记 Caddyfile 中已配置的端口，支持一键复制端口号
- 操作日志、环境设置（配置文件路径、服务名、容器名等）均可在界面里改

## 快速开始

### 演示模式（不碰真实配置）

```bash
go run . --demo
# 打开 http://127.0.0.1:8760，令牌：demo
```

演示模式使用内存配置，不写盘、不执行任何 caddy 命令。

### 宿主机二进制部署（管理 systemd 版 Caddy）

```bash
go build -o caddy-admin .
mkdir -p /opt/caddy-admin
cp caddy-admin public /opt/caddy-admin/   # public 目录要和二进制同级
/opt/caddy-admin/caddy-admin
```

首次启动会在日志里打印访问令牌，并把配置写进当前目录的 `config.json`（权限 0600）。之后用 systemd 托管：

```ini
[Unit]
Description=caddy-admin
After=network.target

[Service]
Type=simple
WorkingDirectory=/opt/caddy-admin
ExecStart=/opt/caddy-admin/caddy-admin
Restart=always

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload && systemctl enable --now caddy-admin
```

默认管理 `/etc/caddy/Caddyfile` 和 `caddy` 服务，可在界面的「环境设置」里改。

### Docker 部署（管理 Docker 版 Caddy）

```bash
mkdir -p data
docker run -d --name caddy-admin \
  -p 8760:8760 \
  -v "$(pwd)/data:/app/data" \
  -v /var/run/docker.sock:/var/run/docker.sock \
  hwaltz/caddy-admin:latest
```

或用仓库里的 compose（默认 `build: .`，想用 Hub 镜像把 `image` 改成 `hwaltz/caddy-admin:latest`）：

```bash
docker compose up -d
```

默认管理名为 `caddy` 的容器，容器内配置路径 `/etc/caddy/Caddyfile`，可在界面里改。

### Docker 部署（管理 systemd 版 Caddy）

需要进入宿主机命名空间执行 systemctl / caddy / ss，compose 里打开这几处注释：

```yaml
volumes:
  - /:/host:rw
pid: host
privileged: true
```

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CADDY_ADMIN_PORT` | `8760` | 监听端口；`PORT` 也可 |
| `CADDY_ADMIN_DATA_DIR` | 容器内 `/app/data`，否则当前目录 | 数据目录（config.json / backups） |
| `CADDY_ADMIN_CONFIG` | `<数据目录>/config.json` | 指定配置文件位置 |
| `CADDY_HOST_ROOT` | `/host` | 容器内看到的宿主机根路径 |
| `DOCKER_SOCKET` | `/var/run/docker.sock` | Docker Engine socket |
| `TZ` | `Asia/Shanghai` | 日志时区 |

## 访问与鉴权

所有 `/api/*` 接口（除 `/api/health`、`/api/login`）需要请求头：

```
Authorization: Bearer <访问令牌>
```

令牌首次启动随机生成并写入 `config.json`，也在启动日志中打印。前端登录后存在浏览器 `localStorage`。忘记令牌可直接查看 `config.json` 或修改后重启。

## 关于「已配置」标记

端口列表会读取**当前编辑器里**的 Caddyfile，把其中出现的端口标为「已配置」，包括：

- 站点地址：`example.com:8080`、`:443`
- 反代上游：`reverse_proxy 127.0.0.1:5244`
- 全局选项：`http_port` / `https_port`
- `http://`、`https://` 和纯域名按默认 80/443 计

注释行不计；`import` 进来的外部文件暂不解析（这些端口会显示为未配置）。

## HTTP API

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/health` | 健康检查（无需鉴权） |
| POST | `/api/login` | 校验令牌（无需鉴权） |
| GET | `/api/status` | 运行状态 / 模式 / 版本 |
| GET | `/api/config` | 读取 Caddyfile |
| POST | `/api/validate` | 校验配置内容 |
| POST | `/api/save` | 备份后保存 |
| POST | `/api/action` | `reload` / `restart` |
| GET / POST | `/api/backups`、`/api/backup`、`/api/backup-content`、`/api/restore` | 备份与恢复 |
| GET / POST | `/api/presets` | 读取 / 保存自定义预设 |
| POST | `/api/hash-password` | 生成 Basic Auth 密码哈希 |
| GET | `/api/ports` | 列出监听端口 |
| GET | `/api/logs` | 操作日志 |
| POST | `/api/settings` | 修改环境设置 |

## 安全提醒

- 默认监听 `0.0.0.0:8760`，**公网暴露前务必套 HTTPS 反代或限制访问来源**
- Docker socket 等价于宿主机 root 权限，只挂载给可信容器
- systemd 模式需要 `privileged: true`，同样只用于可信环境
- `config.json` 含访问令牌，不要提交到版本库

## 构建

```bash
go vet ./...
go build -o caddy-admin .
docker build -t caddy-admin:local .
```

仓库的 GitHub Actions 会在 push 到 `main` 时构建并推送多架构镜像到 Docker Hub。
