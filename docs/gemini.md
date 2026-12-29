# 从 Gemini 网页版和手机端访问项目和桌面

`rw mcp-http` 为单个使用者提供一个 Streamable HTTP 端点。Gemini 通过 HTTPS 访问反向代理，由代理转发到回环地址上的 `rw`。本机模式直接启动同目录的 `rwd`，无需开放 SSH。远程模式复用已有的 SSH 配置和工作区。

## 确认访问范围

| `--access` | Gemini 可调用的工具 |
| --- | --- |
| `read`（默认） | 读取文件 `remote_read`、搜索内容 `remote_search`、查找路径 `remote_glob` |
| `write` | 增加 `remote_edit`、`remote_write`，支持按文件哈希检查冲突 |
| `project` | 再增加 `remote_run`、`remote_job`，支持启动命令、查看日志、等待、取消和 PTY 输入 |
| `full` | 在项目模式的 7 个工具上增加下列 10 个工具，共 17 个 |

**授权 project 相当于允许对方以目标系统账户运行任意命令。** 工作目录只决定命令从哪里启动。命令能访问账户可读的其他目录、环境变量和网络，也能修改账户可写的文件。需要硬隔离时，请在独立受限账户或虚拟机里运行目标程序。只读模式也能读取项目内的隐藏文件，使用前请将凭据移出共享目录。

网关只连接启动时选定的主机。工具调用省略 `host`。前三种模式固定项目。`full` 模式下，文件和任务工具可用 `workspace` 选择同一主机上的其他已注册工作区，省略时使用默认项目。原有 `rw mcp-serve` 仍使用 stdio。

### 完整权限和桌面操作

**完整授权允许查看已登录账户的桌面、控制应用和访问项目外的资源。** 截图和控件文本可能包含其他窗口里的个人信息。只给信任的账户授权，操作前关闭敏感窗口。

| 工具 | 用途 |
| --- | --- |
| `remote_gui_observe` | 获取桌面或窗口快照。macOS 可按标题只读控件，无需截图 |
| `remote_gui_browser` | 新开网页时优先使用目标机的 Ego，其次是 Windows 的 Chrome 扩展，最后使用已授权桌面 |
| `remote_gui_act` | 根据快照操作控件、点击、输入、滚动、切换窗口或发送快捷键 |
| `remote_gui_batch` | 在同一快照上按顺序执行 1 到 16 个动作，遇错停止，已执行的动作保留 |
| `remote_gui_wait` | 等待窗口标题或控件名称出现，返回匹配的快照 |
| `remote_gui_lease` | 查看状态、开始或结束桌面使用、申请或释放短时键鼠控制权 |
| `remote_hosts` | 查看指定主机、运行诊断或停止目标 `rwd`。后续调用可以重新启动它 |
| `remote_workspace` | 列出、注册、重载环境或移除其他工作区。默认项目不能被替换或移除 |
| `remote_transfer` | 上传、下载文件和管理产物。`local_path` 相对于网关的 `<auth-dir>/transfers` 目录，手机本地文件需要先传到网关 |
| `remote_forward` | 打开、列出和关闭 TCP 转发。两端只允许回环地址 |

**网页任务**先看 `provider`。Ego 和 Chrome 返回 `page_id`，用 `read` 获取新引用，完成后关闭自己的网页。`screen` 可能返回整个桌面画面，`navigation_pending=true` 表示尚未发起导航。不要在用户拒绝、接管或投递结果不明后换一种方式重放。详见[浏览器选择和权限](usage.md#自动选择浏览器)。

**Mac 应用**优先传 `window_title` 和 `controls_only=true`。读取控件、直接执行 `invoke` 和 `set_text` 只需辅助功能，无需等待桌面空闲。需要图片时另行授权录屏。[菜单栏 App](mac-app.md) 可以检查权限、暂停和继续。多个稳定字段可[批量填写](usage.md#在同一快照上批量操作)，用 `observe_after=true` 获取一次最终观察。等待异步弹窗时，macOS 会根据通知提前复查。

**Windows 主桌面**默认允许 Agent 自动选择操作方式。优先用文件接口、后台网页和控件填值。主桌面已有程序必须使用键鼠时，先用 `remote_gui_observe` 观察目标窗口，确认返回 `main_control_allowed=true` 后再用 `allow_real_input=true` 操作，无需逐次确认。用户切换到「仅后台」时应停止键鼠操作。只有目标应用运行在独立桌面中时才使用 `desktop=child`。参阅 [Windows 桌面和浏览器操作](windows-background.md)。

检测到本机暂停或接管时停止操作，等用户在本机恢复后重新观察。桌面任务完成后用 `remote_gui_lease` 传入 `action=end_use` 和 `usage_id`。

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
- 要运行构建，把 `--access read` 换成 `--access project`。要操作桌面，请使用 `--access full` 并在目标账户注册桌面工作进程。本机可运行 `& "$dir\rwd.exe" gui-worker --install --state-dir "$dir\state\rwd"`，下方的安装脚本也会在完整模式下执行这一步。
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

## 在 Windows 登录后自动启动和恢复

将 `cloudflared.exe` 和 `tunnel.yml` 放在上面创建的 `$dir` 目录下。先关闭手动启动的隧道和网关，在仓库根目录以平时使用桌面的 Windows 用户运行以下命令。示例开启完整权限，安装脚本默认只读。

```powershell
go build -trimpath -ldflags="-H=windowsgui" -o "$dir\gemini-task.exe" ./cmd/gemini-task
& .\scripts\Install-GeminiTasks.ps1 -PublicUrl $origin -Project $project -Directory $dir -Access full
```

计划任务用 `gemini-task.exe` 在后台运行，启动或自动恢复时不会打开命令行窗口。桌面操作时仍会显示使用提示和结束按钮。

脚本验证隧道配置，注册并启动三个计划任务。Runtime 单独运行 `rwd serve` 和本机任务，Gateway 提供 HTTP MCP，Tunnel 连接 Cloudflare。网关等待 Runtime 就绪，运行中断线也只连接独立服务。已提交的长任务可在客户端断开、网关或隧道重启期间继续运行。保留 `job_id` 以便重新查询结果。

三个任务以当前用户的普通权限运行，登录后自动启动，每分钟尝试启动已退出的进程，已运行的实例不会重复启动。重启后要先登录此用户。系统休眠、关机或用户注销期间服务不可用。进程仍在运行但无响应时，需手动重启。[注册 Windows 子会话](windows-background.md#windows-子会话)后，默认 `auto` 只在登录时启动托盘。显式请求 `desktop=child` 才创建独立桌面。使用网易 UU 远程时请留意同账户多会话冲突。

以下命令可暂停公网服务，保留 Runtime 和现有授权。若需撤销已有授权，请另行执行下方撤销命令。

```powershell
$tasks = 'Infini Remote Gemini Tunnel', 'Infini Remote Gemini Gateway'
foreach ($name in $tasks) {
    Disable-ScheduledTask -TaskName $name | Out-Null
    Stop-ScheduledTask -TaskName $name
}
```

按原配置恢复运行时，先启动网关，再启动隧道。

```powershell
foreach ($name in 'Infini Remote Gemini Gateway', 'Infini Remote Gemini Tunnel') {
    Enable-ScheduledTask -TaskName $name | Out-Null
    Start-ScheduledTask -TaskName $name
}
Get-ScheduledTask -TaskName 'Infini Remote Gemini *' | Select-Object TaskName, State
```

重新安装前，先暂停公网服务，确认已提交的任务全部结束，再停用 `Infini Remote Gemini Runtime`。等待进程退出后再替换程序文件。升级旧版时，如果独立服务尚未注册，先正常关闭由网关启动的旧 `rwd serve` 实例。只关闭启动器可能留下旧进程占用端口或状态目录。更新 `rwd.exe` 后，运行时和桌面 worker 都要用同一份新文件重启。网关连接时会核对运行中服务的文件哈希。

## 连接与撤销

**从项目模式升级到完整模式时需要重新配对。** 同一域名和目标下已有的 `project` 授权仍可调用原来的 7 个工具，刷新令牌不会增加权限。检查当前 Google 账户，在 Gemini 重新关联应用并确认授权页列出了桌面操作。若工具列表仍有缓存，移除后用同一地址重新添加。切换域名、项目或其他权限等级时也需要重新连接。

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

按 [Google MCP 规范](https://developers.google.com/connected-apps/mcp/server-optimization)支持 `2025-03-26`、`2025-06-18` 和 `2025-11-25`。使用[授权码与 PKCE S256](https://developers.google.com/connected-apps/mcp/oauth)，动态注册只接受 Google 的账户关联回调地址。

访问令牌有效期 1 小时，到期后由客户端续期。每次成功续期都会签发新访问令牌，并将刷新令牌的有效期从当次续期起延长 30 天。通过客户端密钥验证的 Gemini 连接可重复使用同一刷新令牌，网络中断丢失响应后仍能重试。无密钥的公开客户端每次续期仍会轮换刷新令牌。授权目录只保存令牌摘要，网关重启后可继续验证。

若 Gemini 提示授权过期，先检查上表中的公网地址，恢复网络后重试。授权目录中的 `refresh-status.json` 仅记录最近一次进入续期处理的时间和结果，不含凭据。没有记录时，不能据此判断授权已失效。`refreshed` 表示网关已签发令牌，`save_failed` 时检查授权目录能否写入。`no_active_grant_or_client_mismatch` 表示缺少有效授权或客户端验证失败，`refresh_token_mismatch` 表示刷新令牌不匹配。若持续不匹配，请核对 Google 账户并从 Gemini 重新配对。
