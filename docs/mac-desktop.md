# macOS 独立桌面

macOS 14 及以上的原生 `rwd gui-worker` 默认使用 `isolated`。你继续使用自己的桌面，Agent 在专用账户的图形登录会话中打开应用、截图、读取控件和输入。无需切换你的桌面空间。仅新建一个空间（Space）、接第二台显示器或快速切换用户，都不能建立这种独立会话。

## 看清 Agent 正在操作哪个窗口

按标题观察窗口时，目标窗口会出现青绿色边框和「暂停 Agent」按钮。边框不拦截点击，也不会抢键盘焦点。移动或缩放窗口时，标记会跟随。窗口最小化或离开当前桌面时，标记会隐藏。窗口太小或被遮住时，仍可使用常驻提示条。

点窗口旁的「暂停 Agent」会暂停**本次桌面使用的所有窗口**。按钮支持 VoiceOver。暂停后边框消失，已提交给应用的操作可能仍会完成。只能在该桌面的提示条点「继续」，然后 Agent 必须重新观察。暂停不影响 SSH 命令或已启动的编译任务。

整桌面截图未指定窗口。要求读取控件时，标记指向观察时的前台窗口。按坐标操作时，标记会跟随该点对应的目标窗口。边框和暂停按钮不出现在 Agent 收到的截图中。

## 在专用桌面上旁观

在屏幕共享窗口里找到专用桌面的提示条。默认「静默」只显示一行，移入鼠标可看最近的操作。点「旁观」可查看最近观察的窗口或全桌面，紫色圆点短暂标出最近的坐标或控件中心。预览约每半秒更新一次，只在该会话的内存中显示，不录像，不额外上传。拖动标题可移位，拖动右下角可缩放，模式、位置和宽度保存在该用户的偏好设置中。

点「暂停」或「接管」会停止更新画面、拒绝后续操作并作废旧引用。接管后可在原应用中手动操作，点「交还」允许 Agent 重新观察。点「结束」可以随时终止当前使用。

## 减少等待和鼠标操作

1. 在 MCP 调用 `remote_gui_observe` 时指定 `window_title` 和 `include_controls: true`。一般检查可以用 `format: "jpeg"`、`max_width: 1024`、`quality: 75`。带宽较低时可先试 `quality: 50`，对比返回的 `image_size`。需要辨认小字或精细图标时可提高宽度并改用 PNG，省略质量参数。
2. 从结果的 `controls` 里按名称、角色和位置确认控件。调用 `remote_gui_act` 时，给按钮传 `action: "invoke"`，替换整个可编辑字段用 `action: "set_text"`。两者都带上本次的 `snapshot_id`、`session_epoch` 和 `control_ref`。支持辅助功能的控件可直接操作，无需先移动鼠标。自绘画布等界面可能没有可用控件。
3. 需要下一步时加 `observe_after: true`，用 `observed_after` 里的新快照和控件引用继续，省去单独的观察请求。若只有警告，先核对应用状态再决定是否重试。填入文字后还要检查保存结果。

使用 CLI 时，以下示例假定已完成下方的账户配置，目标窗口标题含「示例表单」。先用第一条命令确认控件。第二条命令会替换字段内容，需把示例 ID 和 `c3` 换成刚返回的值。

```sh
rw --json gui observe mac-agent --window '示例表单' --format jpeg --max-width 1024 --quality 75
rw --json gui act mac-agent --snapshot SNAPSHOT_ID --epoch SESSION_EPOCH \
  --control c3 --action set_text --text '待确认' --observe-after
rw gui end mac-agent --usage-id USAGE_ID
```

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
