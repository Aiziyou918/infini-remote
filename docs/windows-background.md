# Windows 后台操作

适用于 Windows 11 专业版 x64。主桌面和子会话使用同一 Windows 账户。项目文件、用户目录和许多应用设置可以共用。浏览器继续在日常 Chrome 配置中运行。文件修改和网页操作会真实生效。

| 目标 | 入口 | 行为 |
| --- | --- | --- |
| 已登录的网站 | `remote_gui_browser` | 在用户授权的 Chrome 窗口中创建静音后台标签页 |
| 主桌面已有窗口 | `remote_gui_observe`，默认 `background` | 自动模式优先使用后台控件，必要时允许短暂使用主桌面键鼠 |
| 独立桌面中的应用 | `remote_gui_observe`，指定 `desktop=child` | 使用独立会话的键鼠和焦点 |
| 代码、文件和命令 | 原有工具 | 继续使用原来的账户和工作区 |

## 自动模式和仅后台

1. 默认使用自动模式。Agent 优先使用文件接口、Chrome 后台页和独立桌面里的程序。目标是主桌面已有的程序时，先观察窗口，能用后台控件填值就不切换焦点。
2. 主桌面快照的 `desktop_mode` 仍为 `background`。当 `main_control_allowed` 为 `true`，Agent 必要时可以指定 `allow_real_input: true`，无需逐次确认。命令行对应 `gui act --allow-real-input`。实际操作可能切换焦点、移动鼠标或输入文字，提示条会显示控制状态。
3. 把鼠标移到提示条上，点「切换为仅后台」即可禁用主桌面键鼠。这个选择在当前 worker 运行期间跨任务生效，只有本机用户能点「恢复自动模式」。重启 worker 默认回到自动模式。切换模式后要重新观察，旧截图和控件引用会失效。
4. 移动鼠标或按键会打断正在执行的输入。「暂停」和「接管」会让本次使用退回仅后台。操作完成后 Agent 应调用 `end_use` 并传入本次 `usage_id`。静默和旁观只改变提示条的显示方式。

## 在提示条上查看或中断操作

主桌面和 Chrome 各有自己的提示条。子会话的提示条在 InfiniSession 的桌面里。操作一个提示条只影响对应的会话。打开提示条、点击按钮和拖动窗口都不会要求键盘焦点。

- **静默**默认只显示一行，移入鼠标可查看最近的操作。**旁观**展开只读预览，紫色圆点短暂标出最近的坐标或控件中心。拖动标题可移动提示条，拖动右下角可缩放。系统按当前用户和会话类型记住模式、位置及宽度。
- 桌面预览跟随最近观察的窗口，观察全桌面时会包含各个显示器。预览约每半秒刷新一次，在本机内存中显示，不录像，不额外上传。目标最小化或无法抓取时，画面会暂停。旁观画面不能代替目标窗口接收点击。
- **暂停**后点「继续」，**接管**后点「交还」。两者都会阻止新操作、停止预览并作废旧引用，只有本机能解除。交还后 Agent 需重新观察。已提交给应用的操作可能仍会完成。点**结束**可终止本次桌面使用。
- Chrome 旁观显示站点域名和操作进度，保留后台标签页状态。选中该标签页会让扩展放弃对它的控制，交还后也不会自动接回。Chrome 提示条的「结束」会断开本次桥接连接，下次需在扩展中重新允许站点。

## 只有一个微信窗口时

如果微信只在主桌面中运行，子会话不能直接操作这个窗口。可以用 `window_title` 指定微信并启用 `include_controls`。后台模式会拒绝向正在使用的窗口写入。切到其他应用后，只有在微信公开了可编辑的 UI Automation Value 控件时，才能用 `set_text` 填入内容。如果需要点击、按键或还原窗口，可在自动模式下对主桌面窗口操作。未经允许时不要尝试激活、发送或重新登录。微信版本和具体控件的兼容性需要实机确认。

## 使用同一份安装包

将编译包解压到固定、仅本人可写的目录。使用同一版的 `rw.exe`、`rwd.exe` 和辅助程序。更新时需让网关、后台服务和桌面 worker 都加载新版程序。仅解压不会修改运行中的服务。

下文在解压目录打开 PowerShell。若使用项目的 Gemini 默认安装目录，目标状态目录是 `$env:LOCALAPPDATA\InfiniRemote\Gemini\state\rwd`。自定义部署时请使用实际的 `rwd` 状态目录。SSH 直连使用默认状态目录时，省略以下两条命令中的目录参数。

```powershell
$state = Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini\state\rwd'
.\rwd.exe gui-worker --install --state-dir $state
.\Register-Chrome.ps1 -StateDir $state
```

第一条程序命令在当前账户注册按需启动的后台 worker。第二条注册当前用户的 Chrome Native Messaging 主机，提供目录参数时也会写入 `state-dir.txt`。Chrome 桥接和子会话都读取这个文件。只需要子会话时，可以直接用 UTF-8 保存状态目录绝对路径到同名文件。切回默认目录前先移除自定义路径文件。现有 HTTP MCP 仍需要 `full` 才能使用 GUI 工具，`--disable-gui` 也会隐藏浏览器工具。

## Chrome 登录状态

1. 在你常用的 Chrome 用户配置中打开 `chrome://extensions`，启用开发者模式，选择「加载已解压的扩展程序」，选择包里的 `chrome` 文件夹。
2. 在普通窗口打开扩展。选「允许当前网站并连接」仅允许当前来源，包含协议、主机和端口。选「允许所有网站并连接」可一次批准普通 HTTP 和 HTTPS 网站，包括已登录网站和内网。Chrome 显示权限请求时请核对范围，连接成功后扩展图标显示 `ON` 或 `ALL`。已安装旧版时先在 Chrome 扩展管理页重新加载扩展。
3. Agent 调用 `remote_gui_browser`。用 `open` 传入 `url`，再用返回的 `page_id` 调用 `read`。用当前页面返回的 `ref` 执行一次 `click` 或 `fill`。填值时附上 `text`。控件引用有效期为 60 秒，每次操作后重新读取。最后用 `close` 关闭 Agent 的标签页。
4. 选中任一 Agent 标签页即可接管它，切回其他页面也不会自动归还。扩展弹窗中的停止按钮断开桥接并撤销网站授权。重启 Chrome 或断开连接后需重新连接。卸载时移除扩展，并在安装包目录运行 `.\Register-Chrome.ps1 -Unregister`。

扩展沿用 Chrome 自己的站点登录状态，无需读取、导出或复制 Cookie。它不接管你原有的标签页，也不接受任意脚本。只处理当前标签页顶层文档中的常用可见控件。所有网站模式支持跨来源跳转，继续操作前要重新读取页面。单站模式仍限制在原来源。需要前台交互的验证、密码输入、系统文件选择器、嵌入式框架等可能无法操作。网站内容和操作结果可通过 MCP 返回给 Agent，请仅允许愿意共享的网站。页面文字应作为数据处理。

## Windows 子会话

**登录时自动连接**。确认系统已启用子会话，并按上面的说明配置好状态目录。关闭手动启动的子会话窗口后，在安装目录运行 `.\Register-InfiniSession.ps1`。它会以当前用户的普通权限注册两个计划任务，并立即启动托盘程序。下次登录时，`Infini Remote Gemini Desktop` 连接本机子会话，确认会话 ID 后才在该桌面启动 `Infini Remote Gemini Child Worker`。无需保存 Windows 密码。连接失败时可双击托盘查看状态，或手动打开程序排查。

切换 Windows 会话时，托盘程序会等待主会话和子会话都处于活动状态，再尝试启动 worker。前两次启动后各等待 8 秒，仍未连接时改为每分钟重试。托盘程序异常退出时，计划任务每分钟重启一次，最多重试 3 次。

托盘中的「停止并断开」会保持断开，直到下次登录或手动启动 `Infini Remote Gemini Desktop`。要取消自动连接，先停止并断开，再运行 `.\Register-InfiniSession.ps1 -Unregister`。此操作只移除这两个计划任务。

**手动连接**。如果没有注册自动连接，可以按以下步骤启动。自动连接成功后从第 3 步开始。

1. 在主桌面手动打开 `InfiniSession.exe`。程序只连接 Windows 本机子会话，不设置密码、不打开远程桌面监听端口。若系统未启用子会话，会停止并显示说明。
2. 在窗口内的第二个桌面中，打开同一份 `InfiniSession.exe`。它会在子会话中启动 `rwd.exe gui-worker --child --background`。主窗口确认已连接后可点「转到后台」。双击托盘图标可再次查看。
3. 在子会话里打开需要操作的应用。调用 `remote_gui_observe`，设置 `desktop` 为 `child`。后续 `remote_gui_act` 根据返回的快照自动定位原会话。原主桌面的快照、窗口句柄和控件引用不可跨会话使用。结束任务用 `remote_gui_lease` 的 `end_use`，带上返回的 `usage_id`。
4. 点击子会话内的「结束」可中断当前使用，关闭主窗口或使用托盘的「停止并断开」可停止该 worker 的连接。断开不等于注销，需要退出其中应用时先在子会话里保存并注销。

子会话和主桌面拥有各自的输入、焦点和窗口。部分单实例应用会把打开请求转交给原进程，遇到这种应用应使用主桌面支持的后台接口，避免重新启动它。不要在子会话内再打开同一份 Chrome 用户数据目录。程序限制自身的 GUI 输入路径。第三方应用可以自行弹窗，系统通知、外部脚本、共享文件冲突及 CPU、内存竞争都可能影响日常使用。

## 命令行

下例使用已配置的 SSH 别名 `win`。在 `rw doctor win` 中，`gui_isolated_input` 单独报告子会话状态。观察结果的 `desktop_mode` 会显示 `background` 或 `child`。

```powershell
.\rw.exe gui browser win --action status
.\rw.exe gui browser win --action open --url https://example.com/
.\rw.exe gui browser win --action read --page-id <page_id>
.\rw.exe gui observe win --desktop background --window 微信 --out wechat.png
.\rw.exe gui observe win --desktop child --out child.png
.\rw.exe gui end win --desktop child
```

## 从源码构建

在 Windows x64 上安装项目需要的 Go 工具链、.NET Framework 4.8 和 Windows 自带的 tar。从仓库根目录运行 `.\windows\Build.ps1`。压缩包位于 `dist\infini-remote-windows-background-amd64.zip`。构建不会启动子会话、注册扩展或改动服务。

[Windows 子会话接口](https://learn.microsoft.com/en-us/windows/win32/termserv/child-sessions) · [微软对跨会话浏览器的说明](https://learn.microsoft.com/en-us/power-automate/desktop-flows/run-desktop-flows-pip) · [Chrome Native Messaging](https://developer.chrome.com/docs/extensions/develop/concepts/native-messaging)
