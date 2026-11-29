# 桌面控制可行性评估

Infini Remote 将被控机的桌面操作提供为 AI 工具。第一条链路是 Linux 上的 AI 获取 Windows 的截图和控件信息，选择目标，请 Windows 端执行一次动作，再根据回传结果决定下一步。调用方只需要能调用工具、读取图像。这个流程使用目标机现有的授权图形会话，无需打开远程操作窗口、传输实时视频或创建虚拟屏。

## 参照 Windows-MCP

CursorTouch 的 Windows-MCP 提供快速截屏 `Screenshot` 和含交互元素的 `Snapshot`。`Click` 可以接收控件标签或屏幕坐标，`Type` 可向指定目标输入文本，`WaitFor` 可等待窗口或控件出现。值得借鉴的是 AI 每次如何看到状态、指明动作和核实效果。Infini Remote 的设计将这些请求通过既有远程协议送到目标机，让 Linux、Windows 或 macOS 上的调用方使用同一套工具。[Windows-MCP 工具定义](https://github.com/CursorTouch/Windows-MCP/blob/main/manifest.json)

## 一个动作如何完成

| 步骤 | 调用方与被控端的分工 |
| --- | --- |
| 1. 观察 | AI 调用 `gui.observe`。Windows 用户会话内的 worker 截取桌面或指定窗口，返回截图、快照标识及图像尺寸。需要控件信息时，还返回当前可交互元素的临时编号、名称、角色和在截图中的边界。有些自绘界面只返回截图。 |
| 2. 选择 | AI 从本次结果中选一个控件编号，或在这张截图上选一个像素位置。例如，它可请求点击“确定”按钮，也可点击图中没有控件信息的画布。 |
| 3. 执行 | AI 调用 `gui.act`，带上动作、快照标识和目标。worker 在 Windows 本地解析控件或映射截图坐标，核对目标后执行点击、输入、滚动等动作。需要真实键鼠时，worker 先核对画面、等桌面空闲，再在短暂的租约内激活目标窗口、执行动作，并恢复原来的前台窗口。坐标以回传图像左上角为原点，裁剪偏移、图像缩放、显示器位置和 DPI 换算由被控端负责。 |
| 4. 核实 | worker 返回动作投递情况，并可按请求附新截图或控件状态。若动作会弹出异步对话框，AI 可调用 `gui.wait` 等它出现，再取图。只有观察到预期变化，调用方才判定这一步成功。 |

Linux 调用方通过 `rw` 的 CLI 或 MCP 入口发起请求，`rwd serve` 把请求交给目标用户会话中的 GUI worker。截图通过已有协议的独立数据流返回，MCP 入口将图像内容交给 AI。客户端拿到的截图、坐标和控件编号均关联同一快照。上述接口为设计草案。[P0 进程与能力契约](p0.md)

## 可行性与输入边界

**Linux → Windows 的工具调用流程可行，值得做原型。** Windows-MCP 提供了 Windows 端观察和动作的公开实现。项目归档 `8054198` 的 `docs/desktop-validation.md` 另有 Linux 收到 Windows 窗口截图、专用记事本写入中文并回读的实测。当前 Go 仓库尚待验证控件编号、截图坐标、远程动作和结果回传能在一次工作流里配合。

控件编号只说明 AI 选中了哪个元素。被控端可以调用控件公开的 UI Automation 动作，也可以将其位置用于屏幕点击。后者和直接传坐标一样使用当前交互桌面的鼠标、键盘和前台焦点。在 Windows 正用 noVNC 操作 Linux 时，若另一个窗口盖住了截图中的点击目标，worker 在桌面空闲时把目标窗口激活到前台，再重新核对；仍被遮挡时（例如被置顶窗口盖住），返回目标被遮挡。窗口移动、显示缩放变化或目标消失使旧引用失效时，调用方重新观察。请求可能已执行却未收到回执时，先查询或回读，避免重复点击。[Microsoft 控件模式](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-controlpatternsoverview) · [Windows 输入机制](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-sendinput)

**有人在场时不抢输入。** AI 开始使用桌面时，屏幕上就显示使用提示，直到这次任务的桌面操作全部结束；期间人可以照常操作。被控端优先调用控件接口，不动键鼠。必须使用真实键鼠时，租约只覆盖执行动作的短暂时间，AI 观察和思考期间不占用桌面。worker 先在不抢焦点的情况下重新截取目标窗口、核对画面，等最近一两秒没有真人输入，再取得租约：使用提示切换到操作状态，记下当前的前台窗口和鼠标位置，激活目标窗口并执行动作；完成后恢复原样，提示回到平时状态。底层输入钩子区分注入输入与真人输入，检测到真人输入即停止并让出控制，旧引用随之失效。无人值守要求会话保持活动、不锁屏。完整原则见[需求与价值](requirements.md#桌面操作原则)。[低级鼠标钩子数据](https://learn.microsoft.com/en-us/windows/win32/api/winuser/ns-winuser-msllhookstruct)

首次观察即开始一次桌面使用，调用方也可以提前调用 `gui.use_begin`。顶部提示与屏幕边缘的青紫光晕会一起保留到本次使用结束。短租约期间，提示卡改为显示“AI 正在操作桌面”和停止方式。提示除「结束」按钮外都可点击穿透，前台全屏时一并隐藏，且不抢占焦点。Windows 提示层配置为从桌面画面捕获中排除，观察结果通过 `usage_id`、`overlay_visible` 和 `lease_active` 报告状态。[Microsoft 窗口显示关联](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setwindowdisplayaffinity)

调用方结束任务时调用 `gui.use_end`，可附带 `usage_id`，以免结束新的使用。桌面操作闲置两分钟后，worker 自动结束使用。真人点击提示上的「结束」时，后续桌面调用需要显式开始一次新的使用，旧画面引用和使用编号随即作废。MCP 通过 `remote_gui_lease` 的 `begin_use` 和 `end_use` 调用这两个方法。

真人输入让出后，先重新观察。新的控件动作可直接使用不动键鼠的接口。真实键鼠动作会等待桌面空闲，并在执行前激活窗口快照指定的目标。默认在单次动作后交还桌面。需要连贯执行时，可用 `lease_duration_ms` 保留最多三秒。整桌面快照上的无坐标键盘动作要求观察时的前台窗口仍有焦点。

底层钩子只在等待空闲和短租约期间运行。worker 用 Windows 最近输入时间交叉核对，发现无法解释的输入时拒绝或中断键鼠动作。普通全屏应用的闲置阈值默认为五分钟，可在目标端 worker 环境设置 `RW_GUI_FULLSCREEN_IDLE_SECONDS`。Windows 报告的演示模式和媒体会话里的视频播放仍阻止切换前台。[Windows 最近输入时间](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-getlastinputinfo) · [Windows 媒体会话](https://learn.microsoft.com/en-us/uwp/api/windows.media.control.globalsystemmediatransportcontrolssession)

控件写入会回读活跃值，并返回 `save_verification_required`。应用的未保存标记和关闭提示取决于应用自身，涉及持久化时还应验证文件已保存。

键盘文本按 ASCII、非 ASCII 和换行分组提交，换行统一按一个字符计数。对可读控件，worker 按消费进度节流，等上一组读回后才切换字符类型。一旦控件读回与已提交前缀不匹配，立即停止提交。错误明细里的 `text_runes_last_matching` 表示发生分歧前最后一次匹配的长度。交还前台前给已入队字符留出处理时间，交还后再只读核对。读回与已注入文字匹配并稳定 300 毫秒时为 `settled`，仍可能变化时为 `pending`，缺少可读控件时为 `unavailable`。

带换行的键盘输入先核对目标是可写的 Windows 多行编辑控件。RichEdit 等控件通过 Enter 提交换行，经典 Win32 Edit 使用 Unicode 回车。每个换行的读回等待上限为 350 毫秒。换行未确认时停止，并在错误明细的 `newline_after_runes` 给出该换行前的字符数。无法核对为多行编辑控件时，使用 `set_text`。

`text_runes_injected` 是系统接受的字符数，`text_runes_confirmed` 与兼容字段 `text_runes_delivered` 是只读核对观察到的匹配前缀长度。部分完成、让出或核对超时后，先重新读取控件值再决定是否续写。不可读控件的单次键盘文本限 24 个字符，长文本优先使用 `set_text`。观察结果里的 `value_truncated` 表示返回的控件值只是一部分。

后台多级菜单可在首次 `invoke` 时传入 `lease_duration_ms` 和 `observe_after`，例如 2500 毫秒。用这次观察返回的控件引用调用下一项，再用 `gui.lease_release` 交还前台。后续调用沿用同一租约的截止时间。单次 `key` 会在发出按键后短暂等待应用处理，再进入原有的前台恢复流程。

控件写入（`set_text`）、按钮调用、窗口还原和最大化都可能移动前台焦点或打开弹窗。这些动作先等桌面空闲，使用短租约，并在结束时恢复原前台窗口、目标窗口及动作期间新打开关联窗口的叠放顺序；若系统仍未把焦点还回原前台，结果通过 `focus_restore_failed` 与 `warning` 明确提示。按标题观察最小化窗口时返回 `window_minimized: true`，没有截图和坐标。可对这次窗口快照调用 `gui.act` 的 `restore` 或 `maximize`，动作完成后重新观察。[Microsoft Invoke 模式](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-implementinginvoke)

Windows 拒绝直接激活时，worker 可在同一租约内点击唯一匹配且未被遮挡的任务栏按钮；若无唯一任务栏按钮而目标坐标在屏幕上可见且画面未变，也可直接点击可见目标。激活前未发送任何键鼠输入即失败时，返回 `E_CAPABILITY_UNAVAILABLE` 且 `side_effect_state: none`。在单屏无边框全屏且启用前台锁的环境下，任务栏被全屏窗口覆盖时无法通过点击任务栏切出，调用方可使用控件接口或请使用者切换窗口。

## 首个验证与后续平台

1. **控件路径。** 在已登录的 Windows 会话准备一份记事本临时文档。Linux AI 从快照取得编辑区编号，请 Windows 写入一个唯一的中文标记，再从返回的截图或控件值确认内容只出现一次。整个过程从 Linux 工具调用完成。
2. **坐标路径。** 在 Windows 画图的空白画布上，AI 从缩小后的截图选择一个像素，请求落笔。核对返回的新截图在预期位置出现笔迹。再将画图窗口移动，重发基于旧位置的点击，核对被控端拒绝且桌面没有额外笔迹。
3. **回控与恢复。** 将 noVNC 置于待点击位置上方，验证请求没有把点击送入 noVNC。另在动作投递后中断连接，核对重连后可以观察结果，相同请求不会再次执行。
4. **租约与让出。** AI 执行真实键鼠动作期间，在 Windows 上移动真实鼠标，核对 AI 立即停止、提示文字回到平时状态且光晕持续，基于旧快照的后续动作被拒绝。另在有人持续操作时发起动作，核对 worker 等到桌面空闲才激活目标窗口，动作完成后前台窗口和鼠标位置恢复原样。再核对提示和光晕从首次观察一直显示到任务结束，期间人可以照常操作，点击「结束」后 AI 的后续桌面操作被拒绝。

通过这四项即可判断 Linux → Windows 第一版是否值得推进。Linux 目标端可评估 AT-SPI 控件信息及 Wayland 的截屏、输入授权，macOS 可评估 ScreenCaptureKit 和 Accessibility。三平台共用观察、动作和结果的契约，分别验证平台权限和应用覆盖范围。独立键鼠可以作为今后单独评估的能力。[Linux AT-SPI](https://gnome.pages.gitlab.gnome.org/at-spi2-core/libatspi/) · [Wayland 桌面授权接口](https://flatpak.github.io/xdg-desktop-portal/docs/doc-org.freedesktop.portal.RemoteDesktop.html) · [Apple 窗口截图示例](https://developer.apple.com/documentation/screencapturekit/capturing-screen-content-in-macos) · [macOS 辅助功能授权](https://support.apple.com/guide/mac-help/allow-accessibility-apps-to-access-your-mac-mh43185/mac)
