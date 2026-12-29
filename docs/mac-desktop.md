# macOS 独立桌面

macOS 14 及以上的原生 `rwd gui-worker` 默认使用 `isolated`。你继续使用自己的桌面，Agent 在专用账户的图形登录会话中打开应用、截图、读取控件和输入。无需切换你的桌面空间。仅新建一个空间（Space）、接第二台显示器或快速切换用户，都不能建立这种独立会话。

想在菜单栏检查权限和暂停任务，可先[构建 InfiniRemote.app](mac-app.md)。App 和命令行使用同一个 `rwd`。用 App 内的程序登记后，连接时也要通过该程序启动服务。

## 看清 Agent 正在操作哪个窗口

按标题观察窗口时，目标窗口会出现青绿色边框和「暂停 Agent」按钮。边框不拦截点击，也不会抢键盘焦点。移动或缩放窗口时，标记会跟随。窗口最小化或离开当前桌面时，标记会隐藏。窗口太小或被遮住时，仍可使用常驻提示条。

点窗口旁的「暂停 Agent」会暂停**本次桌面使用的所有窗口**。按钮支持 VoiceOver。暂停后边框消失，已提交给应用的操作可能仍会完成。使用菜单栏 App 时，还可以按 **⌃⌥⌘P** 暂停。再次按键不会恢复。请在该桌面的提示条或菜单栏点「继续」，然后 Agent 必须重新观察。暂停不影响 SSH 命令或已启动的编译任务。

整桌面截图未指定窗口。要求读取控件时，标记指向观察时的前台窗口。按坐标操作时，标记会跟随该点对应的目标窗口。边框和暂停按钮不出现在 Agent 收到的截图中。

## 在专用桌面上旁观

在屏幕共享窗口里找到专用桌面的提示条。默认「静默」只显示一行，移入鼠标可看最近的操作。在带截图的会话中，点「旁观」可查看最近观察的窗口或全桌面，紫色圆点短暂标出最近的坐标或控件中心。预览约每半秒更新一次，只在该会话的内存中显示，不录像，不额外上传。拖动标题可移位，拖动右下角可缩放，模式、位置和宽度保存在该用户的偏好设置中。

点「暂停」或「接管」会停止更新画面、拒绝后续操作并作废旧引用。接管后可在原应用中手动操作，点「交还」允许 Agent 重新观察。点「结束」可以随时终止当前使用。

## 减少等待和鼠标操作

### 只读控件和填表

目标是按钮或文本框时，先用 `remote_gui_observe`，传入 `window_title` 和 `controls_only: true`。原生 worker 从 macOS 辅助功能（AX）读取控件，观察、等待、操作后的复查都不截图，也没有旁观画面。**直接读取和操作控件只需「辅助功能」**。无需等待键鼠空闲。遇到锁屏、安全输入、暂停或接管时停止操作。控件名称、文本和窗口标题仍可能含有敏感信息。

下面示例使用专用账户的 SSH 别名 `mac-agent` 和菜单栏 App。若使用独立的命令行程序，把 `RWD` 换成目标机上已登记的绝对路径。先在专用账户中打开测试表单，再执行第一条观察命令。

```sh
RWD=/Applications/InfiniRemote.app/Contents/MacOS/rwd
rw --json --rwd-bin "$RWD" gui observe mac-agent --window '示例表单' --controls-only
```

从 `controls` 里核对名称、角色和可用状态。下例把可编辑字段的**全部内容**替换为「待确认」。请把示例的 `SNAPSHOT_ID`、`SESSION_EPOCH`、`c3` 和 `USAGE_ID` 换成刚返回的值。

```sh
rw --json --rwd-bin "$RWD" gui act mac-agent --snapshot SNAPSHOT_ID --epoch SESSION_EPOCH \
  --control c3 --action set_text --text '待确认' --observe-after
rw --rwd-bin "$RWD" gui end mac-agent --usage-id USAGE_ID
```

- 标题必须能唯一定位可见、未最小化的窗口。完整标题优先，同等匹配有多个时请补全标题或先处理重名窗口。不要同时指定 `desktop`、`--out`、`--controls=false`、图片格式、质量、宽度或 Base64 选项。
- 纯控件快照只支持带 `control_ref` 的 `invoke`（调用按钮等控件）和 `set_text`（替换字段内容）。`bounds` 是相对窗口的逻辑点，不能作点击坐标。省略键盘、鼠标、`allow_real_input` 和租约参数。worker 会在提交前重新确认目标和本机授权。若应用自行弹出对话框或更改焦点，请重新观察。
- MCP 的 `observe_after: true` 与 CLI 的 `--observe-after` 都会返回 `observed_after`。继续操作时使用其中的新引用。若控件已经变化，先重新观察。若出现 `warning`，先确认动作是否完成。写入后还需验证保存结果。
- 同一快照中多个互不影响的字段可以[一次批量提交](usage.md#在同一快照上批量操作)。若某一步将打开新窗口或改变布局，请在该步骤后重新观察。

### 等待窗口或控件

`remote_gui_wait` 支持 `window_title`、`control_name`、`controls_only`、`timeout_ms` 和 `poll_ms`。例如，等待测试表单出现名为「已保存」的控件时，可在结束桌面使用前执行以下命令。

```sh
rw --json --rwd-bin "$RWD" gui wait mac-agent --usage-id USAGE_ID \
  --window '示例表单' --control '已保存' --controls-only --timeout-ms 5000
```

worker 先检查一次。若目标应用支持通知，窗口、焦点、控件值或布局变化会提前触发复查。应用启动和激活也可能唤醒等待。通知本身不能证明操作成功，仍要检查 `matched` 和返回的 `snapshot`。没有通知时默认每 250 毫秒检查一次，可用 `--poll-ms` 调整。默认超时 10 秒。暂停、接管或会话变更会中断等待。

### 需要画面时

自绘画布、视觉核对和坐标操作需要重新获取带截图的快照，需授予录屏权限。CLI 可以使用 `--format jpeg --max-width 1024 --quality 75`，或为小字和图标选择 `--format png` 并省略质量参数。MCP 对应 `format`、`max_width`、`quality`，同时需要控件时加 `include_controls: true`。没有可用控件时，纯控件模式不会自行转成截图或键鼠输入。

网页任务优先使用 [`remote_gui_browser`](usage.md#自动选择浏览器)。若没有可用的 Ego，macOS 的屏幕路径会在已授权的桌面上请求默认浏览器打开链接，可能切换前台并截图。只允许读取控件时，请避免触发此路径。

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

如已通过[菜单栏 App](mac-app.md#连接与按需启动)登记，请跳过本节。单独使用命令行时，将 `rwd` 放在专用账户的固定路径，例如 `/Users/infiniagent/bin/rwd`。在该账户的图形会话中执行以下命令。

```sh
"$HOME/bin/rwd" gui-worker --install
```

在该账户的「系统设置 → 隐私与安全性」里授权实际启动的 `rwd`。按需授予「辅助功能」「输入监控」和「录屏与系统录音」。纯控件模式可省略录屏和输入监控权限，详见[权限表](mac-app.md#选择需要的权限)。授权后重新执行安装命令。自定义 `--state-dir` 时，注册和连接须使用同一目录。

## 连接与停止

让 SSH 别名（示例为 `mac-agent`）登录专用账户。使用 SSH 时需要允许该账户远程登录。控制端和 MCP 网关都应指向专用账户下同一份 `rwd`。以下示例使用单独登记的命令行程序，并假设已授权录屏。若使用 App，请将程序路径替换成 `/Applications/InfiniRemote.app/Contents/MacOS/rwd`。无录屏权限时可用上面的纯控件示例。

```sh
rw --rwd-bin /Users/infiniagent/bin/rwd gui observe mac-agent --out agent.png
rw --rwd-bin /Users/infiniagent/bin/rwd gui status mac-agent
rw --rwd-bin /Users/infiniagent/bin/rwd doctor mac-agent
rw --rwd-bin /Users/infiniagent/bin/rwd gui end mac-agent
```

- 观察结果和状态中的 `desktop_mode` 表示配置模式。worker 运行后，`doctor` 中的 `gui_isolated_input` 检查带截图的独立桌面输入能力，`gui_controls` 和 `gui_controls_input` 分别检查纯控件模式的读取和操作能力。仅授权辅助功能时，可用 `--controls-only` 验证控件读取能力。
- worker 单独核对图形登录用户、主控制台所属用户、显示器和锁屏状态。无法确认独立桌面时拒绝操作。会话或显示配置变化会使旧快照失效。恢复独立登录后需要重新观察。
- 在专用桌面点击「结束」可停止当前使用。在该桌面手动操作键鼠会中断 Agent 输入。需要完全关闭时，结束桌面使用、断开助手并注销专用账户。可用 `rwd gui-worker --uninstall` 移除按需启动配置。
- 仅在有意允许操作当前桌面时，才在本机执行 `rwd gui-worker --install --desktop-mode shared`。重新执行 `rwd gui-worker --install --desktop-mode isolated` 可恢复默认。GUI 请求不能切换模式。

独立桌面隔开图形会话。两个用户仍共享 CPU、内存、网络及系统设备，普通命令和文件操作受所登录账户的系统权限约束。请将需要的项目目录授权给专用账户，避免用日常账户运行 Agent 命令。

## 从源码编译

菜单栏 App 使用 `./scripts/build-mac-app.sh` 构建。若只需命令行，在安装了 macOS SDK 和项目要求的 Go 工具链的 Mac 上，从仓库根目录执行以下命令。

```sh
mkdir -p bin
MACOSX_DEPLOYMENT_TARGET=14.0 CGO_ENABLED=1 go build -trimpath -mod=readonly -o bin/ ./cmd/rw ./cmd/rwd
```
