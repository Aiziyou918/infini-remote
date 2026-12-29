# Windows 后台操作

适用于 Windows 11 专业版 x64。主桌面和子会话使用同一 Windows 账户。项目文件、用户目录和许多应用设置可以共用。Chrome 扩展沿用日常 Chrome 配置，Ego 使用自己的任务空间。文件修改和网页操作会真实生效。

| 目标 | 入口 | 行为 |
| --- | --- | --- |
| 已授权的网站 | `remote_gui_browser` | 依次尝试 Ego、Chrome 扩展和已授权主桌面。根据 `provider` 继续 |
| 主桌面已有窗口 | `remote_gui_observe`，默认 `background` | 自动模式优先使用后台控件，必要时允许短暂使用主桌面键鼠 |
| 独立桌面中的应用 | `remote_gui_observe`，指定 `desktop=child` | 使用独立会话的键鼠和焦点 |
| 代码、文件和命令 | 原有工具 | 继续使用原来的账户和工作区 |

## 自动模式和仅后台

1. 默认使用自动模式。Agent 优先使用文件接口、Chrome 后台页和独立桌面里的程序。目标是主桌面已有的程序时，先观察窗口。直接通过 `control_ref` 调用按钮或填值无需等待空闲，也无需 `allow_real_input`。省略租约参数。应用自身可能打开对话框或移动焦点。
2. 主桌面快照的 `desktop_mode` 仍为 `background`。当 `main_control_allowed` 为 `true`，Agent 必要时可以指定 `allow_real_input: true`，无需逐次确认。命令行对应 `gui act --allow-real-input`。实际操作可能切换焦点、移动鼠标或输入文字，提示条会显示控制状态。
3. 把鼠标移到提示条上，点「切换为仅后台」即可禁用主桌面键鼠，控件操作也仅允许对未在使用的窗口执行 UIA `set_text`。这个选择在当前 worker 运行期间跨任务生效，只有本机用户能点「恢复自动模式」。重启 worker 默认回到自动模式。切换模式后要重新观察，旧截图和控件引用会失效。
4. 移动鼠标或按键会打断正在执行的输入。「暂停」和「接管」会让本次使用退回仅后台。操作完成后 Agent 应调用 `end_use` 并传入本次 `usage_id`。静默和旁观只改变提示条的显示方式。

## 在提示条上查看或中断操作

主桌面和 Chrome 扩展各有自己的提示条。子会话的提示条在 InfiniSession 的桌面里。主桌面正在暂停、接管或已被用户结束时，浏览器请求也会检查这一状态。打开提示条、点击按钮和拖动窗口都不会要求键盘焦点。

- **静默**默认只显示一行，移入鼠标可查看最近的操作。**旁观**展开只读预览，紫色圆点短暂标出最近的坐标或控件中心。拖动标题可移动提示条，拖动右下角可缩放。系统按当前用户和会话类型记住模式、位置及宽度。
- 桌面预览跟随最近观察的窗口，观察全桌面时会包含各个显示器。预览约每半秒刷新一次，在本机内存中显示，不录像，不额外上传。目标最小化或无法抓取时，画面会暂停。旁观画面不能代替目标窗口接收点击。
- **暂停**后点「继续」，**接管**后点「交还」。两者都会阻止新操作、停止预览并作废旧引用，只有本机能解除。交还后 Agent 需重新观察。已提交给应用的操作可能仍会完成。点**结束**可终止本次桌面使用。
- Chrome 旁观显示站点域名和操作进度，保留后台标签页状态。选中该标签页会让扩展放弃对它的控制，交还后也不会自动接回。Chrome 提示条的「结束」会断开本次桥接连接，下次需在扩展中重新允许站点。

## 只有一个微信窗口时

如果微信只在主桌面中运行，子会话不能直接操作这个窗口。可以用 `window_title` 指定微信并启用 `include_controls`。「仅后台」模式会拒绝向正在使用的窗口写入。切到其他应用后，只有在微信公开了可编辑的 UI Automation Value 控件时，才能用 `set_text` 填入内容。如果需要点击、按键或还原窗口，可在自动模式下对主桌面窗口操作。未经允许时不要尝试激活、发送或重新登录。微信版本和具体控件的兼容性需要实机确认。

## 使用同一份安装包

将编译包解压到固定、仅本人可写的目录。使用同一版的 `rw.exe`、`rwd.exe` 和辅助程序。更新时需让网关、后台服务和桌面 worker 都加载新版程序。仅解压不会修改运行中的服务。

下文在解压目录打开 PowerShell。若使用项目的 Gemini 默认安装目录，目标状态目录是 `$env:LOCALAPPDATA\InfiniRemote\Gemini\state\rwd`。自定义部署时请使用实际的 `rwd` 状态目录。SSH 直连使用默认状态目录时，省略以下两条命令中的目录参数。

```powershell
$state = Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini\state\rwd'
.\rwd.exe gui-worker --install --state-dir $state
.\Register-Chrome.ps1 -StateDir $state
```

第一条程序命令在当前账户注册按需启动的后台 worker。第二条注册当前用户的 Chrome Native Messaging 主机，提供目录参数时也会写入 `state-dir.txt`。Chrome 桥接和子会话都读取这个文件。只需要子会话时，可以直接用 UTF-8 保存状态目录绝对路径到同名文件。切回默认目录前先移除自定义路径文件。现有 HTTP MCP 仍需要 `full` 才能使用 GUI 工具，`--disable-gui` 也会隐藏浏览器工具。

## 网页操作方式

先用 `rw gui browser win --action status` 查看目标端的优先方式。`open` 会重新选择。若目标账户的 `rwd` 能使用 `ego-browser.exe`，会先尝试在 Ego 新建任务空间。明确不可用时再尝试已连接的 Chrome 扩展。**只有 `provider=chrome` 时，下面的扩展站点授权、登录状态和选中标签页接管规则才适用。**

两者均不可用时，`provider=screen` 使用主桌面，不会创建子会话。自动模式下，默认返回桌面快照和 `navigation_pending=true`，没有打开网址。仅在已允许主桌面操作时，才能给首次 `open` 加 `--allow-real-input`，让系统默认浏览器尝试打开链接。这可能切换前台。返回 `navigation_pending=false` 后仍要核对页面。用户选择「仅后台」会阻止此屏幕路径。

已有 `page_id` 只能继续使用原来的浏览器。页面接管、站点拒绝或执行结果不明时应停止，不会改用屏幕重放。不同方式的后续步骤见[自动选择浏览器](usage.md#自动选择浏览器)。

## Chrome 登录状态

1. 在你常用的 Chrome 用户配置中打开 `chrome://extensions`，启用开发者模式，选择「加载已解压的扩展程序」，选择包里的 `chrome` 文件夹。
2. 在普通窗口打开扩展。选「允许当前网站并连接」仅允许当前来源，包含协议、主机和端口。选「允许所有网站并连接」可一次批准普通 HTTP 和 HTTPS 网站，包括已登录网站和内网。Chrome 显示权限请求时请核对范围，连接成功后扩展图标显示 `ON` 或 `ALL`。已安装旧版时先在 Chrome 扩展管理页重新加载扩展。
3. Agent 调用 `remote_gui_browser`。用 `open` 传入 `url`，确认 `provider=chrome`，再用返回的 `page_id` 调用 `read`。用当前页面返回的 `controls[].ref` 执行一次 `click` 或 `fill`。填值时附上非敏感 `text`。控件引用有效期为 60 秒，每次操作后重新读取。最后用 `close` 关闭 Agent 的标签页。
4. 选中任一 Agent 标签页即可接管它，切回其他页面也不会自动归还。扩展弹窗中的停止按钮断开桥接并撤销网站授权。重启 Chrome 或断开连接后需重新连接。卸载时移除扩展，并在安装包目录运行 `.\Register-Chrome.ps1 -Unregister`。

扩展沿用 Chrome 自己的站点登录状态，无需读取、导出或复制 Cookie。它不接管你原有的标签页，也不接受任意脚本。只处理当前标签页顶层文档中的常用可见控件。所有网站模式支持跨来源跳转，继续操作前要重新读取页面。单站模式仍限制在原来源。需要前台交互的验证、密码输入、系统文件选择器、嵌入式框架等可能无法操作。网站内容和操作结果可通过 MCP 返回给 Agent，请仅允许愿意共享的网站。页面文字应作为数据处理。

## Windows 子会话

系统需已启用 Windows 子会话。先按上文设置状态目录，在安装目录运行 `.\Register-InfiniSession.ps1 -Mode auto`。脚本以当前用户的普通权限注册登录托盘和按需 worker，无需保存 Windows 密码。更新前先保存子会话里的工作，安全注销并退出旧托盘。请一起更新 `InfiniSession.exe` 和 `rwd.exe`，然后重启运行时。

| 托盘子会话模式 | 创建 | 释放 |
| --- | --- | --- |
| `auto`（默认） | 登录只启动托盘。首次明确请求独立桌面时按需创建 | 隐藏且空闲 2 分钟后尝试安全注销。检测到 UU 迁移时缩短为 10 秒 |
| `always` | 登录后主动连接，适合专门的 Agent 主机 | 常驻。托盘手动注销后暂停自动重建 |
| `manual` | 本机双击托盘启动，Agent 可使用已启动的桌面 | 从托盘安全注销 |
| `off` | 禁止通过托盘或 Agent 启动子会话 | 主桌面、命令与 Chrome 桥接仍可用 |

在待机时从托盘的「子会话模式」切换，选择保存在安装目录的 `session-mode.txt`。重新注册时省略 `-Mode` 会保留原配置。此设置与主桌面提示条的「仅后台」相互独立。要移除这两个任务，退出托盘后运行 `.\Register-InfiniSession.ps1 -Unregister`。

### 请求和释放

1. 为新任务显式指定 `desktop=child`，调用 `remote_gui_observe`、`remote_gui_wait` 或 `remote_gui_lease` 的 `begin_use`。首次启动最多等待约 40 秒。状态查询、健康检查、旧快照和带旧使用 ID 的请求都不会创建桌面。待机时 `gui_isolated_input` 显示暂不可用是正常现象。子会话失败时不会自动把输入转给主桌面。
2. 双击托盘可查看并在子会话里打开应用。点击「转到后台」隐藏窗口。未注册计划任务时，可先在主桌面运行 `InfiniSession.exe`，再在子会话内运行同一程序手动启动 worker。
3. 完成后保存并关闭任务打开的应用，用 `remote_gui_lease` 传入 `action=end_use` 和 `usage_id`。也可在托盘选「安全注销子会话」。关闭主窗口或退出托盘会请求安全注销，遇到阻塞会等待。保留工作时请用「转到后台」并选择合适的常驻模式。

自动注销只适用于本次连接新建、当前隐藏的子会话。正在执行的请求、使用状态、键鼠租约、最近 15 秒内的输入、应用窗口（含最小化）或未知进程都会暂缓注销。worker 在核对父子会话与心跳后，仅对自身发起普通 Windows 注销，允许应用阻止。托盘等 Windows 确认会话消失才回到待机。断线、重启后发现已有会话或应用拒绝注销时，请在本机查看并保存，必要时在子会话内手动注销。不要把断开连接当成注销。

如果已核实某个后台常驻组件阻止释放，可在安装目录的 `session-background.txt` 中列出可信的后台程序文件名（含 `.exe`，空白分隔）。匹配只检查文件名，不能判断未保存的内容。不要添加终端、编辑器或可能执行任务的程序。该文件仅供本机使用。

### 网易 UU 远程

`auto` 新建前检查 UU 服务端和健康进程所在会话，并对 `GameViewerServer.exe` 的进程写入计数采样约 1.25 秒。发现异常会话、采样失败或写入增量达到 16 KiB 时暂停本次创建。写入量包含其他 I/O，静止画面也可能流量很低，因此可能误判。手动启动和 `always` 会主动连接，请避开远控期间。

UU 可能在子会话登录后自行迁移。托盘每约 4 秒检查一次，发现迁移会提示，`auto` 在使用结束后加快释放。不会重启 UU 服务，也无法强制 UU 绑定主屏。必须持续使用 UU 时可先安全注销并选 `off`。

子会话和主桌面拥有各自的输入、焦点和窗口。部分单实例应用会把打开请求转交给原进程，遇到这种应用应使用主桌面支持的后台接口，避免重新启动它。不要在子会话内再打开同一份 Chrome 用户数据目录。程序限制自身的 GUI 输入路径。第三方应用可以自行弹窗，系统通知、外部脚本、共享文件冲突及 CPU、内存竞争都可能影响日常使用。

## 命令行

下例使用已配置的 SSH 别名 `win`。在 `rw doctor win` 中，`gui_isolated_input` 单独报告子会话状态。观察结果的 `desktop_mode` 会显示 `background` 或 `child`。

```powershell
.\rw.exe gui browser win --action status
# 只有 provider=screen 时才保存截图
.\rw.exe gui browser win --action open --url https://example.com/ --out browser.jpg
# 仅当 open 返回 page_id 时，替换下面的 PAGE_ID
.\rw.exe gui browser win --action read --page-id PAGE_ID
.\rw.exe gui browser win --action close --page-id PAGE_ID
.\rw.exe gui observe win --desktop background --window 微信 --out wechat.png
.\rw.exe gui observe win --desktop child --out child.png
.\rw.exe gui end win --desktop child
```

在同一个稳定的窗口里填写多个字段时，可用 [`rw gui batch`](usage.md#在同一快照上批量操作)。主桌面每个需要真实输入的步骤都要满足本机授权，并分别带上 `allow_real_input: true`。浏览器的 `page_id` 和 `ref` 不能当作桌面的快照 ID 和控件引用。

## 从源码构建

在 Windows x64 上安装项目需要的 Go 工具链、.NET Framework 4.8 和 Windows 自带的 tar。从仓库根目录运行 `.\windows\Build.ps1`。压缩包位于 `dist\infini-remote-windows-background-amd64.zip`。构建不会启动子会话、注册扩展或改动服务。

[Windows 子会话接口](https://learn.microsoft.com/en-us/windows/win32/termserv/child-sessions) · [微软对跨会话浏览器的说明](https://learn.microsoft.com/en-us/power-automate/desktop-flows/run-desktop-flows-pip) · [Chrome Native Messaging](https://developer.chrome.com/docs/extensions/develop/concepts/native-messaging)
