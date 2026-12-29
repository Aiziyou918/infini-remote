# 命令与排障

[返回首页](../README.md) · [快速开始](../README.md#快速开始)

## 版本检查与升级

使用引导上传或显式选择的 `rwd` 时，`rw` 会核对正在运行的 `serve` 哈希。若仍是旧实例，普通调用返回 `E_VERSION_MISMATCH`，`rw doctor` 可查询实际运行版本。准备好升级时，用相同连接选项运行 `rw shutdown <host>`，再连接启动所选版本。

只通过 MCP 操作时，在 `remote_hosts` 中指定 `host`，用 `action: "doctor"` 查看版本，准备好后用 `action: "shutdown"` 停止旧实例。下一次普通工具调用会启动所选版本。旧版连接程序有时只能确认服务已接受停止请求，此时返回 `shutting_down: true`。

## MCP 与传输权限

启动 MCP 时，用可重复指定的 `rw mcp-serve --local-transfer-root <目录>` 授权上传和下载使用的本地目录。不需要远程桌面工具时可加 `--disable-gui` 隐藏 `remote_gui_*` 工具。MCP 握手返回精简的 `instructions`，需要给 Claude Code、Codex、Cursor 等 Agent 提供完整触发与使用指引时，可将 [skills/infini-remote/SKILL.md](../skills/infini-remote/SKILL.md) 安装到对应 Agent 的 skills 目录。所有端口转发的远端目标均须为回环地址，MCP 的本地监听地址也须为回环地址。上传续传时保留原 `request_id`。未完成的上传暂存保留七天。

Gemini 网页版和手机端可按[远程 MCP 接入指南](gemini.md)连接本机或 SSH 主机。`rw mcp-http` 提供带 OAuth 授权的 Streamable HTTP 端点，默认只读。用 `rw mcp-pair` 在本机生成一次性配对码或撤销授权。`--access project` 允许以目标账户执行命令。`--access full` 提供全部 16 个工具，包含 Chrome 后台标签页、桌面截图与键鼠操作、工作区和主机管理、文件传输及回环端口转发。升级后需要重新配对才能获得新权限。Windows 可[安装计划任务](gemini.md#在-windows-登录后自动启动和恢复)自动恢复网关和隧道。

## 工作区与文件

`rw upload` 和 `rw download` 都使用 `<host> <workspace> <remote_path> <local_path>`。`rw run` 用 `--cwd` 指定单次任务的工作目录，用可重复的 `--env NAME=VALUE` 覆盖环境变量。

`rw --json workspace list <host>` 返回当前的工作区配置。用 `rw workspace add <host> --setup-script <script> <name> <root_path>` 重新登记同名工作区会更新配置并生成新快照。配置里的脚本内容未变、脚本引用的文件已更新时，用 `rw workspace reload-env <host> <name>` 按现有配置重建快照。

`rw read` 和 `rw edit` 可以用 `--encoding` 指定已知的文本编码，例如 `iso-8859-1` 或 `windows-1252`。编辑时沿用读取时指定的编码。

## Windows 桌面

Windows 主桌面默认使用自动模式。以 SSH 使用的同一账户执行 `rwd gui-worker --install`，可注册按需启动的交互式计划任务。该用户已登录且桌面可用时，`rw gui observe <host> --out <local_path>` 会在需要时启动 worker。Agent 优先通过后台接口完成任务。需要操作主桌面已有程序时，可短暂使用键鼠，用户可以在本机提示条切换为「仅后台」。需要独立键鼠和焦点时，在 InfiniSession 中使用 `--desktop child`。Chrome 扩展支持单站或所有普通网站，沿用已有登录状态。详见 [Windows 桌面和浏览器操作](windows-background.md)。使用自定义状态目录时，注册和连接都要指定同一个 `--state-dir`。`rwd gui-worker --uninstall` 移除注册。

`rw doctor` 显示 Windows 计划任务指向的 `rwd`，后台 worker 日志写入状态目录的 `gui-worker.log`。

## macOS 桌面

macOS 14 或更新版本的原生 worker 默认使用独立桌面（`isolated`）。让专用标准用户通过屏幕共享登录虚拟显示器，在该账户下运行 `rwd gui-worker --install`，SSH 和 MCP 也连接该账户。如果无法确认独立会话，worker 会拒绝截图和输入，不会自动改用主桌面。单机可用 `rw mac-session` 配合 Agent Desktop 保持登录。详见[独立桌面的配置、授权和构建说明](mac-desktop.md)。

在 macOS 上频繁更新时，可将 `rwd` 打包为固定路径的 App，并用同一个代码签名身份和 App 标识符签名每个版本。首次给该 App 授权，以后更换前用 `codesign -d -r-` 比较签名要求。更新整个 App 并重新注册 worker，原来的命令入口可以链接到 App 内的 `rwd`。 [Apple 代码签名说明](https://developer.apple.com/documentation/technotes/tn3127-inside-code-signing-requirements/)

macOS 锁屏时暂停截图和输入。安全输入开启时暂停远程键鼠输入。切换离开全屏前台窗口需要桌面空闲至少五分钟，可通过桌面工作进程的 `RW_GUI_FULLSCREEN_IDLE_SECONDS` 调整。前台应用请求保持显示器唤醒时，远程桌面操作会暂停。

使用 launchd 用户服务托管 macOS 的 `rwd serve` 时，可在服务环境里把 `RWD_LAUNCHD_LABEL` 设为该服务的标签。`rw doctor` 核对服务的 PID 与当前服务器一致后，才会报告该托管模式支持 SSH 断线后的任务存活。macOS SSH 回归可通过 `RW_SSH_MACOS`、`RW_SSH_MACOS_RWD` 和 `RW_SSH_MACOS_STATE_DIR` 指定测试实例。设置 `RW_SSH_MACOS_WINDOW` 可额外测试指定窗口的截图。

## 观察窗口和接管

`rw gui observe` 默认读取控件并使用 PNG。日常检查可加 `--format jpeg --max-width 1024 --quality 75`，只需要画面时加 `--controls=false`。在 `rw --json gui act` 后加 `--observe-after` 可以在同一次调用中取得 `observed_after`，下一步使用其中的新快照 ID 和控件引用。macOS 上可点目标窗口旁的「暂停 Agent」，再在本机提示条继续。详见[窗口标记与辅助功能操作示例](mac-desktop.md#减少等待和鼠标操作)。

调用 `rw gui observe <host> --window '<窗口标题>' --out <local_path>` 获取窗口截图和可访问控件。省略 `--window` 会按桌面排列合成所有显示器的截图。macOS 和 Windows 使用相同的桌面提示文案、租约倒计时和「结束」按钮。操作前等待桌面空闲，租约期间检测到真人输入会终止操作并使旧快照失效。macOS 键盘快捷键可用 `Command+S` 等组合，坐标操作会重新核对目标窗口和附近像素。多行键盘输入需要可验证的多行文本区，逐次确认输入的文字和换行。`maximize` 填满窗口所在显示器的可用区域，`restore` 可还原最小化的窗口或恢复本次桌面工作进程记录的最大化前位置和大小。

首次 `rw gui observe <host>` 会显示桌面使用提示。可以用 `rw gui begin <host>` 显式开始，用 `rw gui end <host> --usage-id <id>` 结束。真人从桌面提示上结束使用后，需要重新执行 `begin` 才能继续观察。

在提示条上点「旁观」可展开只读预览，点「静默」收起。拖动标题可移位，拖动右下角可调整预览大小。点「暂停」或「接管」会停止更新画面并使旧快照失效。只有在该桌面点「继续」或「交还」后，Agent 才能重新观察。点「结束」可随时终止本次使用。用 `rw gui status <host>` 查看当前模式。独立会话内的提示条只在该会话中显示。详见 [Windows 后台操作](windows-background.md) 和 [macOS 独立桌面](mac-desktop.md)。

如果 MCP 客户端看不到图片块，调用 `remote_gui_observe` 时可传 `{"window_title":"目标窗口标题","include_image_base64":true,"format":"jpeg","max_width":1024,"quality":75}`。在可信的本地环境把返回文本中的 `image_base64` 解码成临时 JPEG 后查看。图片块仍保留，默认不在文本里重复图片。JPEG 质量可设为 1 到 100。开启文本回传时，截图最多 150 KiB，必要时会降低质量或缩小尺寸。坐标以实际返回的 `image_width` 和 `image_height` 为准。如果出现 `controls_truncated`，关闭文本图片回传再读完整控件树。截图包含敏感信息时不要将 Base64 写入日志或发到外部解码网站。

Linux → Windows 的桌面工具调用流程、截图坐标约定和首轮实机验收见[桌面控制可行性评估](desktop-feasibility.md)。
