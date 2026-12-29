![Infini Remote · 一个 AI 会话，调用 Linux、Windows 和 macOS 上的工具](docs/images/infini-remote.png)

<p align="center">
  <a href="#快速开始">快速开始</a> ·
  <a href="#接入-ai-助手">接入 AI 助手</a> ·
  <a href="docs/gemini.md">Gemini 网页与手机端</a> ·
  <a href="docs/windows-background.md">Windows</a> ·
  <a href="docs/mac-desktop.md">macOS</a> ·
  <a href="docs/mac-app.md">菜单栏 App</a>
</p>

**Infini Remote 让 AI 助手直接使用你已有的开发环境。** 你可以在 Mac 上和 AI 对话，让它在 Windows 上改代码、跑测试，再去 Linux 服务器查日志。项目和工具链留在各自的机器上，不用为每台电脑单独安装 AI 助手。

> 在 `win` 的 `store` 项目里找出结算测试失败的原因。修好后重跑测试，再打开测试订单 #1024，核对 3 件单价 25 元的商品是否合计 75 元。不要创建新订单。

完成这件事，AI 可以用 SSH 搜索和修改项目、运行测试，再通过桌面工具检查实际界面。你可以一直留在同一个会话里。

## 从测试日志到实际界面

### 记住任务 ID，随时回来查结果

用 `--wait-ms 0` 提交任务，`rw` 会立即返回任务 ID。下面的示例在 Windows 上用本机直连运行了 Go 测试，再用两次独立调用确认任务成功并取回日志。图中省略了连接参数。

![命令行实测记录。同一任务从 running 变为 succeeded，日志显示 TestCheckout 通过](docs/images/job-recovery.png)

长时间编译时，先用 `rw doctor win` 检查 `job_survival`。目标机支持断线存活时，即使 SSH 断开，也能重连后凭原 ID 继续读日志，无需重新编译。

### 让 AI 在后台操作，需要时接管

打开网页时，`remote_gui_browser` 优先使用目标机上的 Ego 任务空间，其次是 Windows 上已连接的 Chrome 扩展，最后才使用已授权桌面。遇到拒绝、接管或无法确认的操作就停止。[查看浏览器选择和权限](docs/usage.md#自动选择浏览器)

使用 Windows Chrome 扩展时，Agent 可以在已授权的后台标签页里沿用你的登录状态。选中它创建的标签页，就能接管该页面。操作桌面应用时，点提示条上的「旁观」可以看进度，点「切换为仅后台」可以禁止 Agent 使用主桌面的鼠标和键盘。

![Windows 旁观提示条显示示例订单合计 75 元，右侧是 Chrome 扩展的单站和所有网站授权选项](docs/images/windows-controls.png)

*以上界面由项目的 Windows 提示条和 Chrome 扩展渲染，订单与网站均为演示数据。*

在 Mac 上，Agent 可以用 `--controls-only` 通过「辅助功能」读取表单和操作控件，全程无需截图。已知同一窗口里要填写的几个字段时，用 [`gui batch`](docs/usage.md#在同一快照上批量操作) 一次提交。需要等待弹窗时，macOS 会根据界面变化提前检查。[查看 macOS 操作示例](docs/mac-desktop.md#减少等待和鼠标操作)

目标窗口会显示青绿色边框，点窗口旁的「暂停 Agent」即可暂停本次桌面控制。[菜单栏 App](docs/mac-app.md) 还提供权限检查和全局暂停快捷键 **⌃⌥⌘P**。只有在运行 Agent 的桌面上通过菜单或提示条才能继续。

需要让 AI 独立使用键鼠时，可配置 [Windows 子会话](docs/windows-background.md#windows-子会话) 或 [macOS 独立桌面](docs/mac-desktop.md)。Windows 子会话默认按需创建，空闲后安全注销。使用网易 UU 远程时，可切换到 `off` 避免新建子会话。仅在主桌面打开的窗口仍需通过主桌面操作，自动模式下可能短暂切换焦点。

## 快速开始

`rw` 在控制端提供命令行和 MCP 工具，`rwd` 在目标机执行操作。两端都支持 Linux、Windows 和 macOS。如果只想从手机连接自己的电脑，可以直接看 [Gemini 配置指南](docs/gemini.md#在-windows-上运行)，本机模式无需开启 SSH。

以下示例从 Linux 或 macOS 连接一台 Windows x64 电脑。控制端需要 Go 1.26+、SSH 和 SFTP。先确认 `ssh win` 能登录目标机，并把示例路径换成已有的项目目录。

```bash
git clone https://github.com/Aiziyou918/infini-remote.git
cd infini-remote

# 在控制端构建客户端和 Windows 目标程序
go build -o bin/rw ./cmd/rw
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o bin/rwd-windows-amd64.exe ./cmd/rwd

# 首次连接时，rw 可通过 SSH 和 SFTP 上传匹配的 rwd
./bin/rw doctor win
./bin/rw workspace add win store 'C:\code\store'
./bin/rw read --limit 20 win store README.md

# 若目标机已安装 Go，在项目目录运行测试
./bin/rw run --workspace store win 'go test ./...'
```

修改文件前，先用 `rw --json read` 获取完整的 `sha256`。编辑时带上该版本的哈希，文件被其他人改动后会返回 `E_CONFLICT`，便于重新读取并调整补丁。

## 接入 AI 助手

| 使用场景 | 连接方式 | 从这里开始 |
| --- | --- | --- |
| Codex、Claude Code、Cursor 等支持本地 MCP 的客户端 | `rw mcp-serve` 通过 stdio 复用 SSH 配置，可连接多台主机 | [Agent 使用指南](skills/infini-remote/SKILL.md) |
| Gemini 网页版或手机端 | `rw mcp-http` 通过 HTTPS 和 OAuth 连接一台指定主机，默认只读 | [部署网关与配对](docs/gemini.md) |
| 终端、脚本或 CI | `rw --json` 返回任务 ID、文件哈希和结构化错误 | [命令与排障](docs/usage.md) |

在支持 `mcpServers` 的客户端中，可添加以下配置。把程序路径替换为刚编译的 `rw` 的绝对路径。这里先关闭桌面工具，需要操作图形应用时，完成桌面配置并移除 `--disable-gui`。

```json
{
  "mcpServers": {
    "infini-remote": {
      "command": "/absolute/path/to/bin/rw",
      "args": ["mcp-serve", "--disable-gui"]
    }
  }
}
```

**权限提醒**　关闭桌面工具仍允许运行命令。命令继承目标账户的权限，可能访问项目目录以外的文件和网络。只连接可信客户端，按需使用受限账户。文件内容、日志和截图可能返回给 AI。

## 更多文档

- [命令与排障](docs/usage.md) · 版本升级、工作区环境、文件传输、端口转发和截图参数
- [浏览器选择](docs/usage.md#自动选择浏览器) · Ego 任务空间、Windows Chrome 扩展与桌面操作
- [Windows 桌面与 Chrome](docs/windows-background.md) · 后台标签页、子会话和本机接管
- [macOS 独立桌面](docs/mac-desktop.md) · [菜单栏 App](docs/mac-app.md)、虚拟显示器、纯控件模式与屏幕录制授权
- [设计目标](docs/requirements.md) · [协议与验收](docs/p0.md) · [桌面控制设计](docs/desktop-feasibility.md)

在仓库根目录运行 `go build ./cmd/...` 检查构建，运行 `go test ./...` 执行测试。
