# 从 Gemini 网页版和手机端访问项目

`rw mcp-http` 为单个使用者提供一个 Streamable HTTP 端点。Gemini 通过 HTTPS 访问反向代理，由代理转发到回环地址上的 `rw`。本机模式直接启动同目录的 `rwd`，无需开放 SSH。远程模式复用已有的 SSH 配置和工作区。

## 确认访问范围

| `--access` | Gemini 可调用的工具 |
| --- | --- |
| `read`（默认） | 读取文件 `remote_read`、搜索内容 `remote_search`、查找路径 `remote_glob` |
| `write` | 增加 `remote_edit`、`remote_write`，支持按文件哈希检查冲突 |
| `project` | 再增加 `remote_run`、`remote_job`，支持启动命令、查看日志、等待、取消和 PTY 输入 |

**授权 project 相当于允许对方以目标系统账户运行任意命令。** 工作目录只决定命令从哪里启动。命令能访问账户可读的其他目录、环境变量和网络，也能修改账户可写的文件。需要硬隔离时，请在独立受限账户或虚拟机里运行目标程序。只读模式也能读取项目内的隐藏文件，使用前请将凭据移出共享目录。

网关固定主机和工作区。工具调用无需传入 `host` 或 `workspace`。HTTP 入口不提供工作区管理、主机管理、桌面控制、端口转发或访问网关本机任意路径的传输工具。原有 `rw mcp-serve` 仍使用 stdio。

## 在 Windows 上运行

在仓库根目录用 PowerShell 构建。把 `$project` 换成需要共享的目录，把 `$origin` 换成独立的 HTTPS 域名。程序和授权目录都放到项目外，确保其他用户无权写入。

```powershell
$dir = Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini'
$project = (Get-Location).Path
$origin = 'https://mcp.example.com'
New-Item -ItemType Directory -Force -Path $dir | Out-Null
go build -o "$dir\rw.exe" ./cmd/rw
go build -o "$dir\rwd.exe" ./cmd/rwd
& "$dir\rw.exe" mcp-http --listen 127.0.0.1:18731 --public-url $origin --auth-dir "$dir\state" --local-root $project --access read
```

- 网关和隧道须保持运行。用 Ctrl+C 停止。每个实例单独使用一个私有 `--auth-dir`，Unix 权限设为 `0700`。本机模式使用其中的 `rwd` 子目录保存独立的工作区和任务记录。
- 要连接另一台机器，请先用 `rw workspace list <host>` 确认项目，启动时用 `--host <host> --workspace <name>` 替换 `--local-root <path>`。换绑 SSH 别名或工作区前请撤销旧授权。
- 要运行构建，把 `--access read` 换成 `--access project`。切换域名、项目或权限后需重新连接。Gemini 可能缓存工具定义，变更工具集后请重新添加应用。
- 长任务可指定 `wait_timeout_ms: 0`，取得 `job_id` 后用 `remote_job` 读取日志。单次等待上限 60 秒。请求体上限 2 MiB，单次读取或日志请求最多 256 KiB。

## 用 Cloudflare Tunnel 发布

在已授权该域名的 Cloudflare 账户中，按[官方隧道配置指南](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/create-local-tunnel/)创建独立隧道。将子域名的代理 CNAME 指向 `<隧道 UUID>.cfargotunnel.com`。下面的配置保存到例如 `$dir\tunnel.yml`。凭据和隧道配置保存在项目外。

```yaml
tunnel: <隧道 UUID>
credentials-file: 'C:\path\to\tunnel.json'
ingress:
  - hostname: mcp.example.com
    service: http://127.0.0.1:18731
    originRequest:
      httpHostHeader: mcp.example.com
  - service: http_status:404
```

在另一个终端运行 `cloudflared tunnel --config <配置文件绝对路径> run`。网关只接受配置的 Host 和经 HTTPS 到达代理的请求。代理需要覆盖 `X-Forwarded-Proto` 为真实外部协议，保留 `Authorization`，转发整站的路径与查询参数。不要在 OAuth 和 MCP 路径前插入交互式登录或挑战页面，不要记录令牌、配对码和授权请求内容。停止服务时先关闭隧道，再关闭网关。

## 连接与撤销

1. 在电脑上进入 [Gemini 已关联的应用](https://gemini.google.com/apps)，选择 **Custom apps → Add a custom app**。填入 `https://mcp.example.com/mcp`，使用自动注册。按 [Google 账户要求](https://support.google.com/gemini/answer/17209137?hl=en)，该入口受地区、年龄、语言、账户类型和历史记录设置限制。
2. 从 Gemini 发起连接，确认浏览器进入你自己的 HTTPS 域名的 `/authorize` 页面。另开一个本机 PowerShell 窗口执行下面的命令，复制 10 分钟内有效的一次性配对码。只在刚才的授权页输入，不要发给聊天机器人。
3. 确认权限后返回 Gemini。同一 Google 账户可在网页端和手机端使用。可先试「用 Infini Remote 读取 README.md 的前 5 行」。重新配对会替换已有授权。

```powershell
$dir = Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini'
& "$dir\rw.exe" mcp-pair --auth-dir "$dir\state"
```

在 Gemini 解除关联，或随时从本机执行下面的命令。撤销会阻止后续调用，已经启动的任务仍独立运行。

```powershell
$dir = Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini'
& "$dir\rw.exe" mcp-pair --auth-dir "$dir\state" --revoke
```

## 连接诊断

| 检查 | 正常结果 |
| --- | --- |
| 访问 `/.well-known/oauth-protected-resource/mcp` | 返回 JSON，`resource` 为完整公网 MCP URL |
| 访问 `/.well-known/oauth-authorization-server` | 返回同域的客户端注册、授权、令牌和撤销地址 |
| 未配对直接访问 `/mcp` | HTTP 401 和 `WWW-Authenticate`，说明需要 OAuth |
| 授权后用 GET 访问 `/mcp` | HTTP 405，使用无状态 POST 传输 |
| HTTP 403 | 核对 Host、来源、HTTPS 转发头。授权表单还要检查配对码是否过期 |
| HTTP 502 或 Cloudflare 1033 | 确认网关监听端口和隧道连接状态 |

按 [Google MCP 规范](https://developers.google.com/connected-apps/mcp/server-optimization)支持 `2025-03-26`、`2025-06-18` 和 `2025-11-25`。使用[授权码与 PKCE S256](https://developers.google.com/connected-apps/mcp/oauth)，动态注册只接受 Google 的账户关联回调地址。访问令牌有效期 1 小时，刷新令牌有效期 30 天，每次刷新均轮换。授权目录保存令牌摘要，网关重启后可继续验证。
