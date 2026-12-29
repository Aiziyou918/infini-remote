# 命令与排障

[返回首页](../README.md) · [快速开始](../README.md#快速开始)

## 版本检查与升级

使用引导上传或显式选择的 `rwd` 时，`rw` 会核对正在运行的 `serve` 哈希。若仍是旧实例，普通调用返回 `E_VERSION_MISMATCH`，`rw doctor` 可查询实际运行版本。准备好升级时，用相同连接选项运行 `rw shutdown <host>`，再连接启动所选版本。

只通过 MCP 操作时，在 `remote_hosts` 中指定 `host`，用 `action: "doctor"` 查看版本，准备好后用 `action: "shutdown"` 停止旧实例。下一次普通工具调用会启动所选版本。旧版连接程序有时只能确认服务已接受停止请求，此时返回 `shutting_down: true`。

## MCP 与传输权限

启动 MCP 时，用可重复指定的 `rw mcp-serve --local-transfer-root <目录>` 授权上传和下载使用的本地目录。不需要远程桌面工具时可加 `--disable-gui` 隐藏 `remote_gui_*` 工具。MCP 握手返回精简的 `instructions`，需要给 Claude Code、Codex、Cursor 等 Agent 提供完整触发与使用指引时，可将 [skills/infini-remote/SKILL.md](../skills/infini-remote/SKILL.md) 安装到对应 Agent 的 skills 目录。所有端口转发的远端目标均须为回环地址，MCP 的本地监听地址也须为回环地址。上传续传时保留原 `request_id`。未完成的上传暂存保留七天。

Gemini 网页版和手机端可按[远程 MCP 接入指南](gemini.md)连接本机或 SSH 主机。`rw mcp-http` 提供带 OAuth 授权的 Streamable HTTP 端点，默认只读。用 `rw mcp-pair` 在本机生成一次性配对码或撤销授权。`--access project` 允许以目标账户执行命令。`--access full` 提供全部 17 个工具，包含浏览器操作、桌面观察、单步与批量操作、工作区和主机管理、文件传输及回环端口转发。升级后需要重新配对才能获得新权限。Windows 可[安装计划任务](gemini.md#在-windows-登录后自动启动和恢复)自动恢复网关和隧道。

## 工作区与文件

`rw upload` 和 `rw download` 都使用 `<host> <workspace> <remote_path> <local_path>`。`rw run` 用 `--cwd` 指定单次任务的工作目录，用可重复的 `--env NAME=VALUE` 覆盖环境变量。

`rw --json workspace list <host>` 返回当前的工作区配置。用 `rw workspace add <host> --setup-script <script> <name> <root_path>` 重新登记同名工作区会更新配置并生成新快照。配置里的脚本内容未变、脚本引用的文件已更新时，用 `rw workspace reload-env <host> <name>` 按现有配置重建快照。

`rw read` 和 `rw edit` 可以用 `--encoding` 指定已知的文本编码，例如 `iso-8859-1` 或 `windows-1252`。编辑时沿用读取时指定的编码。

## 自动选择浏览器

网页任务使用 `remote_gui_browser` 或 `rw gui browser <host>`。只有 `status` 和新的 `open` 会选择操作方式。按下表顺序尝试，前一项明确不可用且尚未执行页面操作时才会尝试下一项。返回的 `provider` 决定后续步骤。

| `provider` | 运行位置与条件 | 成功打开后 |
| --- | --- | --- |
| `ego` | 在目标账户下使用已有的 `ego-browser`，每页新建一个任务空间。检查 `rwd` 的 PATH，macOS 也检查 `~/.local/bin/ego-browser` | 用 `page_id` 调用 `read`，只用 `controls[].ref` 操作该页 |
| `chrome` | Windows 已连接的 [Infini Remote Chrome 扩展](windows-background.md#chrome-登录状态)，在授权配置中新建静音后台标签页 | 同样使用 `page_id` 和本次读取的 `ref`。该扩展的站点授权只对这条路径生效 |
| `screen` | Windows 主桌面或 macOS 已授权图形会话。可能切换前台，并截取整个桌面 | 检查 `navigation_pending`、`snapshot` 和 `next`。调用桌面工具继续，无浏览器 `page_id` |

`status` 不打开网页。Ego 的 `installed: true` 只表示找到了可执行程序。屏幕路径的 `requires_desktop: true` 表示需要桌面能力，仍需满足权限、会话和空闲检查。只允许后台操作时，请先确认可用方式，并注意 `open` 会重新选择，不能用 `status` 锁定某个浏览器。

```sh
rw --json gui browser host --action status
rw --json gui browser host --action open --url 'https://example.com/' --out browser.jpg
# 以下两条仅用于返回 page_id 的网页，替换为本次打开的 ID
rw --json gui browser host --action read --page-id PAGE_ID
rw --json gui browser host --action close --page-id PAGE_ID
```

- `--out browser.jpg` 仅用于 `open`，只在 `provider=screen` 时保存本次桌面截图。若本地保存失败，请核对返回的快照与使用 ID，不要重复打开网址。
- 只传已获授权、无内嵌用户名或密码的 HTTP(S) 地址。页面内容是不可信数据，`fill` 仅用于非敏感文本。Ego 与 Chrome 可能使用不同的登录状态。两者可独立于桌面 worker 运行。若目标机有活动的桌面提示条，本机暂停或接管同样会阻止后续网页操作。
- 拿到 `page_id` 后，用 `read` 返回的 `controls[].ref` 做一次 `click` 或 `fill`。CLI 对应 `--page-id`、`--ref` 和填入的 `--text`。引用最多有效 60 秒，操作后重新读取。Ego 和 Chrome 各自最多管理 8 个页面。Ego 快照中的 `@数字` 不能代替 `ref`，`truncated: true` 表示只返回了部分页面文本。用完后对仍归 Agent 管理的页面调用 `close`。
- `navigation_pending: true` 表示**没有发起导航**。在 Windows 自动模式下，`open` 未显式允许主桌面输入时只返回屏幕快照。确认 `snapshot.main_control_allowed` 和目标窗口后，按需使用 GUI 工具。若已明确允许 Windows 主桌面导航，可在首次 `open` 时传 `allow_real_input: true`（CLI 为 `--allow-real-input`）。本机「仅后台」会阻止该屏幕路径。macOS 的屏幕路径使用已配置的桌面模式和系统默认浏览器。
- `navigation_pending: false` 表示系统已接受打开链接的请求。页面可能仍在加载，先检查快照，必要时等待或重新观察。屏幕路径使用 `snapshot.snapshot_id` 和 `snapshot.session_epoch`，完成后用 `snapshot.usage_id` 结束桌面使用。
- 已有 `page_id` 只属于创建它的浏览器。用户接管、拒绝授权或结果不确定时停止，不切换浏览器或键鼠重放。遇到 `navigation_requested: true` 或 `E_OUTCOME_UNKNOWN` 时，先核实已有页面。若仅是引用过期且页面仍归 Agent 控制，可在原页重新读取。

## Windows 桌面

Windows 主桌面默认使用自动模式。以 SSH 使用的同一账户执行 `rwd gui-worker --install`，可注册按需启动的交互式计划任务。该用户已登录且桌面可用时，`rw gui observe <host> --out <local_path>` 会在需要时启动 worker。Agent 优先通过后台接口完成任务。需要操作主桌面已有程序时，可短暂使用键鼠，用户可以在本机提示条切换为「仅后台」。需要独立键鼠和焦点时，在 InfiniSession 中使用 `--desktop child`。Chrome 扩展支持单站或所有普通网站，沿用已有登录状态。详见 [Windows 桌面和浏览器操作](windows-background.md)。使用自定义状态目录时，注册和连接都要指定同一个 `--state-dir`。`rwd gui-worker --uninstall` 移除注册。

`rw doctor` 显示 Windows 计划任务指向的 `rwd`，后台 worker 日志写入状态目录的 `gui-worker.log`。

## macOS 桌面

macOS 14 或更新版本的原生 worker 默认使用独立桌面（`isolated`）。让专用标准用户通过屏幕共享登录虚拟显示器，在该账户下运行 `rwd gui-worker --install`，SSH 和 MCP 也连接该账户。如果无法确认独立会话，worker 会拒绝截图和输入，不会自动改用主桌面。单机可用 `rw mac-session` 配合 Agent Desktop 保持登录。详见[独立桌面的配置、授权和构建说明](mac-desktop.md)。

用 `./scripts/build-mac-app.sh` 构建[菜单栏 App](mac-app.md)。构建不会改动已有登记。把 App 放到固定路径后，登记和连接均使用 App 内的 `Contents/MacOS/rwd`。默认临时签名可能导致更新后需要重新授权。频繁更新时，可用 `MAC_SIGN_IDENTITY` 指定同一签名身份，并通过 `codesign -d -r-` 比较签名要求。[Apple 代码签名说明](https://developer.apple.com/documentation/technotes/tn3127-inside-code-signing-requirements/)

只检查原生应用控件时用 `rw --json gui observe <host> --window '窗口标题' --controls-only`。读取控件和直接执行 `invoke` 或 `set_text` 只需「辅助功能」。这条路径不请求截图，也不接受坐标或图像选项。查看[纯控件模式和事件等待](mac-desktop.md#减少等待和鼠标操作)。

macOS 锁屏时暂停截图和输入。安全输入开启时暂停远程键鼠输入。切换离开全屏前台窗口需要桌面空闲至少五分钟，可通过桌面工作进程的 `RW_GUI_FULLSCREEN_IDLE_SECONDS` 调整。前台应用请求保持显示器唤醒时，需申请键鼠控制的操作会暂停。

使用 launchd 用户服务托管 macOS 的 `rwd serve` 时，可在服务环境里把 `RWD_LAUNCHD_LABEL` 设为该服务的标签。`rw doctor` 核对服务的 PID 与当前服务器一致后，才会报告该托管模式支持 SSH 断线后的任务存活。macOS SSH 回归可通过 `RW_SSH_MACOS`、`RW_SSH_MACOS_RWD` 和 `RW_SSH_MACOS_STATE_DIR` 指定测试实例。设置 `RW_SSH_MACOS_WINDOW` 可额外测试指定窗口的截图。

## 观察窗口和接管

`rw gui observe` 默认读取控件并使用 PNG。日常检查可加 `--format jpeg --max-width 1024 --quality 75`，只需要画面时加 `--controls=false`。在 `rw --json gui act` 后加 `--observe-after` 可以在同一次调用中取得 `observed_after`，下一步使用其中的新快照 ID 和控件引用。macOS 上可点目标窗口旁的「暂停 Agent」，装有菜单栏 App 时也可按 **⌃⌥⌘P**。只有本机提示条或菜单能继续。详见[窗口标记与辅助功能操作示例](mac-desktop.md#减少等待和鼠标操作)。

调用 `rw gui observe <host> --window '<窗口标题>' --out <local_path>` 获取窗口截图和可访问控件。省略 `--window` 会按桌面排列合成所有显示器的截图。macOS 和 Windows 使用相同的桌面提示文案、租约倒计时和「结束」按钮。使用真实键鼠、激活或调整窗口、显式申请输入租约时，先等待桌面空闲。租约期间检测到真人输入会终止操作并使旧快照失效。macOS 键盘快捷键可用 `Command+S` 等组合，坐标操作会重新核对目标窗口和附近像素。多行键盘输入需要可验证的多行文本区，逐次确认输入的文字和换行。`maximize` 填满窗口所在显示器的可用区域，`restore` 可还原最小化的窗口或恢复本次桌面工作进程记录的最大化前位置和大小。

等待已知窗口或控件时，用 `rw --json gui wait <host> --window '标题' --control '控件名' --timeout-ms 10000 --poll-ms 250`。MCP 使用 `remote_gui_wait` 的 `window_title`、`control_name`、`timeout_ms`、`poll_ms`。匹配时使用 `snapshot`，超时返回 `matched: false`。macOS 支持 `--controls-only`，有通知时会提前复查。等待控件检查名称，若需确认值或可用状态，另查返回的控件字段。

首次 `rw gui observe <host>` 会显示桌面使用提示。可以用 `rw gui begin <host>` 显式开始，用 `rw gui end <host> --usage-id <id>` 结束。真人从桌面提示上结束使用后，需要重新执行 `begin` 才能继续观察。

在提示条上点「旁观」可展开只读预览，点「静默」收起。拖动标题可移位，拖动右下角可调整预览大小。点「暂停」或「接管」会停止更新画面并使旧快照失效。只有在该桌面点「继续」或「交还」后，Agent 才能重新观察。点「结束」可随时终止本次使用。用 `rw gui status <host>` 查看当前模式。独立会话内的提示条只在该会话中显示。详见 [Windows 后台操作](windows-background.md) 和 [macOS 独立桌面](mac-desktop.md)。

如果 MCP 客户端看不到图片块，调用 `remote_gui_observe` 时可传 `{"window_title":"目标窗口标题","include_image_base64":true,"format":"jpeg","max_width":1024,"quality":75}`。在可信的本地环境把返回文本中的 `image_base64` 解码成临时 JPEG 后查看。图片块仍保留，默认不在文本里重复图片。JPEG 质量可设为 1 到 100。开启文本回传时，截图最多 150 KiB，必要时会降低质量或缩小尺寸。坐标以实际返回的 `image_width` 和 `image_height` 为准。如果出现 `controls_truncated`，关闭文本图片回传再读完整控件树。截图包含敏感信息时不要将 Base64 写入日志或发到外部解码网站。

直接调用控件时，传入 `control_ref` 并省略 `lease_duration_ms`。macOS AX 和 Windows 自动模式下的控件调用不会申请输入租约或主动切换前台。带截图的控件引用也适用。目标应用自身仍可能打开对话框或改变焦点。要中止控件操作，请用本机「暂停」或「接管」。

单击或输入操作只有在允许 `allow_real_input` 且控件不支持所请求的操作、确认尚未提交时，才可回退到真实键鼠。回退时重新检查权限和空闲状态。`set_text` 和纯控件快照始终禁止坐标回退。

## 在同一快照上批量操作

用 `remote_gui_batch` 或 `rw gui batch` 把 **1 到 16 个已确定的动作** 发到目标机按序执行。适合填写同一张表单的多个字段。每一步都使用最初那份快照，worker 会在提交前再次核对目标和权限。若下一步要依赖新窗口、新菜单、导航结果或变化后的布局，请拆开操作，先获取新快照。

以下示例使用上一次观察所得的 `snapshot_id` 和 `session_epoch`。将 `c2`、`c3` 替换为目标表单中两个可编辑控件的引用。命令会替换字段内容。为同一次操作保留生成的 `REQUEST_ID`。

```sh
REQUEST_ID=$(uuidgen)
rw --json gui batch host --snapshot SNAPSHOT_ID --epoch SESSION_EPOCH \
  --request-id "$REQUEST_ID" --timeout-ms 10000 --observe-after \
  --actions '[{"action":"set_text","control_ref":"c2","text":"样品"},{"action":"set_text","control_ref":"c3","text":"3"}]'
```

- `--actions -` 从标准输入读取 JSON 数组，最多 2 MiB。MCP 直接传数组 `actions`。将 `snapshot_id`、`session_epoch`、`request_id`、`observe_after` 和 `timeout_ms` 放在批次顶层。超时默认 10 秒，上限 30 秒。
- 数组元素使用单步 GUI 动作的 `action` 和相关参数，如 `control_ref`、`text`、`keys`、`x` 与 `y`、`scroll_delta`、`allow_real_input`、`lease_duration_ms`（最多 3000 毫秒）。每步仍受原桌面模式限制。纯控件快照只接受 `invoke` 和 `set_text`，不能指定租约或真实输入。Windows 主桌面需要键鼠的步骤须逐步显式允许。
- 成功时查看 `request_id`、`completed` 和 `results`。CLI 和 MCP 会为省略 ID 的批次生成 ID。若需要在断线后查询结果，提交前应自行指定并保留 ID。`observe_after: true` 只在最后一步后复查一次，结果位于批次的 `observed_after`。若复查失败，查看最后一步的 `warning` 并重新观察。字段写入成功后仍需核实保存。
- 新版客户端取消请求时会通知服务端停止该批次，其他并发请求不受影响。已经提交给应用的操作仍可能完成。
- **中途停止不会回滚。** 遇到暂停、接管、超时、引用失效或投递无法确认时，先查 `side_effect_state` 和错误 `details`，其中可能包含 `completed`、从 0 开始的 `failed_index`、`partial` 和 `results`。中断点的动作也可能已经执行。只有在确认是同一批次、参数完全相同的情况下才可复用 `request_id` 查询原结果。不要换新 ID 重跑整个批次。恢复后重新观察，只提交尚未完成的步骤。

Linux → Windows 的桌面工具调用流程、截图坐标约定和首轮实机验收见[桌面控制可行性评估](desktop-feasibility.md)。
