# macOS 独立桌面

macOS 14 及以上的原生 `rwd gui-worker` 默认使用 `isolated`。你继续使用自己的桌面，Agent 在专用账户的图形登录会话中打开应用、截图、读取控件和输入。无需切换你的桌面空间。仅新建一个空间（Space）、接第二台显示器或快速切换用户，都不能建立这种独立会话。

## 在专用桌面上旁观

在屏幕共享窗口里找到专用桌面的提示条。默认「静默」只显示一行，移入鼠标可看最近的操作。点「旁观」可查看最近观察的窗口或全桌面，紫色圆点短暂标出最近的坐标或控件中心。预览约每半秒更新一次，只在该会话的内存中显示，不录像，不额外上传。拖动标题可移位，拖动右下角可缩放，模式、位置和宽度保存在该用户的偏好设置中。

点「暂停」或「接管」会停止更新画面、拒绝后续操作并作废旧引用。已提交给应用的操作可能仍会完成。只有在该桌面点「继续」或「交还」，Agent 才能重新观察。点「结束」可以随时终止当前使用。预览只供查看，需要手动操作时请在原应用中进行。

## 账户与登录

在 Mac 上建立标准用户，例如 `infiniagent`。首次登录完成系统设置后切回日常账户。为专用账户选择以下一种登录方式，并在使用期间保持连接。

- **另一台 Mac**。使用 [Apple 远程桌面的虚拟显示器选项](https://support.apple.com/zh-cn/guide/remote-desktop/apd4f46319e/mac)，以专用账户认证并选择「连接到虚拟显示器」。如果看到日常账户的桌面，断开连接。
- **同一台 Mac**。在「系统设置 → 通用 → 共享 → 屏幕共享」中允许专用账户。按 [Agent Desktop 的手动安装说明](https://github.com/kyle-meinhardt/agent-desktop)取得第三方 CLI。下面的命令假设 `agent-desktop` 和 `rw` 都在日常账户的 PATH 中。无需另行注册 Codex MCP。

```sh
agent-desktop configure infiniagent --user infiniagent
agent-desktop action infiniagent screenshot --output "$HOME/infiniagent-preview.png"
```

仅在 Mac 本地输入密码。先查看预览，确认画面属于专用账户，然后在日常账户执行以下命令。

```sh
agent-desktop approve infiniagent
rw mac-session --user infiniagent
```

`rw mac-session` 在前台保持本地连接。可用 `--helper /绝对路径/agent-desktop` 指定程序，用 `--profile 名称` 指定已有配置。它只调用助手的 [status 工具](https://github.com/kyle-meinhardt/agent-desktop/blob/e8b8a5bb0be24f4a1da68ddd1d7463cfd163e33f/Sources/AgentDesktop/AgentServer.swift#L178-L190)，每 5 秒确认虚拟会话、登录身份和本地批准状态。验证失败就退出。按 Ctrl+C 断开助手连接不会撤销系统权限，也不会主动注销专用账户。助手不随本包分发。

## 在专用账户登记 worker

将 `rwd` 放在专用账户的固定路径，例如 `/Users/infiniagent/bin/rwd`。在该账户的图形会话中执行以下命令。

```sh
"$HOME/bin/rwd" gui-worker --install
```

在该账户的「系统设置 → 隐私与安全性」里授权实际启动的 `rwd`。截图需要「录屏与系统录音」，读取和操作控件需要「辅助功能」（名称因系统版本而异），远程输入还需要「输入监控」。授权后重新执行安装命令。自定义 `--state-dir` 时，注册和连接须使用同一目录。

## 连接与停止

让 SSH 别名（示例为 `mac-agent`）登录专用账户。使用 SSH 时需要允许该账户远程登录。控制端和 MCP 网关都应指向专用账户下同一份 `rwd`。以下命令分别用于按需启动并观察、查看状态、检查能力和结束桌面使用。

```sh
rw --rwd-bin /Users/infiniagent/bin/rwd gui observe mac-agent --out agent.png
rw --rwd-bin /Users/infiniagent/bin/rwd gui status mac-agent
rw --rwd-bin /Users/infiniagent/bin/rwd doctor mac-agent
rw --rwd-bin /Users/infiniagent/bin/rwd gui end mac-agent
```

- 观察结果和状态中的 `desktop_mode` 表示配置模式。worker 运行后，`doctor` 中的 `gui_isolated_input` 表示当前是否可输入。MCP 继续使用 `remote_gui_observe`、`remote_gui_act` 和 `remote_gui_lease`。
- worker 单独核对图形登录用户、主控制台所属用户、显示器和锁屏状态。无法确认独立桌面时拒绝操作。会话或显示配置变化会使旧快照失效。恢复独立登录后需要重新观察。
- 在专用桌面点击「结束」可停止当前使用。在该桌面手动操作键鼠会中断 Agent 输入。需要完全关闭时，结束桌面使用、断开助手并注销专用账户。可用 `rwd gui-worker --uninstall` 移除按需启动配置。
- 仅在有意允许操作当前桌面时，才在本机执行 `rwd gui-worker --install --desktop-mode shared`。重新执行 `rwd gui-worker --install --desktop-mode isolated` 可恢复默认。GUI 请求不能切换模式。

独立桌面隔开图形会话。两个用户仍共享 CPU、内存、网络及系统设备，普通命令和文件操作受所登录账户的系统权限约束。请将需要的项目目录授权给专用账户，避免用日常账户运行 Agent 命令。

## 从源码编译

在安装了 macOS SDK 和项目要求的 Go 工具链的 Mac 上，从仓库根目录执行以下命令。

```sh
mkdir -p bin
MACOSX_DEPLOYMENT_TARGET=14.0 CGO_ENABLED=1 go build -trimpath -mod=readonly -o bin/ ./cmd/rw ./cmd/rwd
```
