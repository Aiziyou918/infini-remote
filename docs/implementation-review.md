# 首版实现评估

评估对象是 `340720f` 之上尚未提交的首版实现：`cmd/`、`internal/`、`pkg/`、`test/`，约 14k 行 Go。2026-11-28 完成首轮评估，同日在修复后的代码上做了第二轮复测和桌面实测。

## 方法

- 在 james-win（Windows 11，Go 1.26.0 自动工具链）上执行 `go build`、`go vet`，交叉编译 linux、darwin，运行 `go test ./...`。
- 在 james-win 上交叉编译 Linux 版 `rw` 和 Windows 版 `rwd`，从 Linux 工作电脑经真实 SSH 连接 james-win 实测。目标端为 OpenSSH_for_Windows 9.5p2，默认 shell 为 cmd。工作区和状态目录均使用临时目录，测试后已清理。
- 第二轮用同样的方法，逐条复测 I1–I10。
- 桌面实测在 james-win 的控制台会话（session 1，双屏合计 5120×1440，缩放 125%）上进行，测试时有人正在使用这个桌面。从 Linux 经 MCP 调用，只操作评估时自己打开的记事本窗口。
- 未覆盖：macOS 与 Linux 目标机真机，默认 shell 为 PowerShell 的 Windows OpenSSH，画图落笔，noVNC 遮挡，GUI 动作的断线重连。

## 第二轮复测

构建、`go vet`、交叉编译和 `go test ./...` 全部通过。没有配置目标机和桌面时，SSH 集成测试和 GUI 真机测试显示为 SKIP，不再计为通过。

| 编号 | 状态 | 复测结果 |
| --- | --- | --- |
| I1 | 已修复 | 目标机 PATH 中没有 `rwd`，`rw doctor` 从零引导成功，耗时 2.35 s。默认 shell 为 PowerShell 的 sshd 未实测；在 PowerShell 中从用户目录执行同一路径可以运行。 |
| I2 | 部分修复 | 新增 `test/ssh_integration_test.go`，覆盖引导、断连后任务存活和 PID 一致性，未配置目标机时明确跳过。该用例需要控制端装有 Go，尚未在真实目标机上跑通，cmd 和 PowerShell 两种默认 shell 都没有结果。 |
| I3 | 已验证 | 新增 `rwd gui-worker --install`，以当前用户注册仅按需启动的计划任务，交互令牌、最低权限、无登录触发器。从 SSH 注册后，`gui observe` 在 1.07 s 内把 worker 拉起到 session 1，取得双屏截图；被其他窗口完全挡住的窗口也能截到。新问题见 I12、I15。 |
| I4 | 部分 | 打开文件后，Win11 记事本的编辑区是 `RichEditD2DPT` 子窗口，控件路径可以写入和回读。菜单、工具栏和弹出对话框都在 XAML 容器里，拿不到控件，仍需要 UI Automation。新问题见 I17。 |
| I5 | 部分通过 | 真人输入能触发让出；提示条不显示。见下文"桌面实测"和 I14。 |
| I6 | 改需求关闭 | R4 改为"每次 `run` 是独立进程，可按次指定 `cwd` 和环境变量"。实测 `--cwd sub --env RWTEST=hello` 生效；下一次 `run` 回到工作区根目录，变量为空；`..\..` 和盘符 `cwd` 返回 `E_OUTSIDE_WORKSPACE`。**这是需求变更，需项目负责人确认。** |
| I7 | 已修复 | GBK 文件读出正确中文，标为 `gbk`。按中文 `old_text` 编辑后，下载的字节与预期 GBK 编码完全一致。写入 GBK 无法表示的字符时返回 `E_INVALID_PARAMS`，文件不变。 |
| I8 | 已修复 | `-oProxyCommand=…` 形式的主机名返回 `E_INVALID_PARAMS`，没有副作用。ssh 和 sftp 在主机名前加了 `--`，MCP 走同一校验。 |
| I9 | 已修复 | 主机名无法解析、远端 `rwd` 不存在，都返回 `E_CONNECT`、`side_effect_state: none`、`retryable: true`。 |
| I10 | 已修复 | `go.mod` 已区分直接依赖，仍要求 Go 1.26。`upload` 与 `download` 参数顺序一致。日志第一页即返回 `eof: true`。任务 `pid` 前后一致，指向子进程；异步启动时首次返回的任务还没有 `pid`。README 已更新。代码仍未提交。 |

回归项均无退化：

- 任务运行中强杀 `rwd serve` 后重连，任务正常结束，退出码 3 保留。
- MCP 有 14 个工具，参数定义合计约 4.0k 字符（首轮约 5.9k）；同一会话内首次调用 1.38 s，之后每次约 5–10 ms。

运行真实 SSH 回归的方法：用 `RW_SSH_WINDOWS_CMD` 和 `RW_SSH_WINDOWS_POWERSHELL` 分别指定两种默认 shell 的 Windows OpenSSH 测试目标，然后运行 `go test -v ./test -run TestWindowsSSHBootstrapAndJobSurvival`。可选环境变量：

- `RW_SSH_CONFIG`：测试用的 SSH 配置。
- `RW_SSH_WINDOWS_ARCH`：目标架构。
- `RW_SSH_WINDOWS_GUI`：设为 `cmd` 或 `powershell`，额外验证按需启动和截图传输。前提是同一账户已有可用的交互桌面。

## 桌面实测

按[桌面控制可行性评估](desktop-feasibility.md)列出的四项，在 james-win 上实测：

| 项目 | 结果 | 说明 |
| --- | --- | --- |
| 1 控件路径 | 通过 | 对记事本编辑区 `set_text`，写入唯一的中文标记，没有动键鼠。回读控件值，标记只出现一次，截图一致。 |
| 2 坐标路径 | 部分通过 | 用真实键鼠点击记事本编辑区并输入中文，结果正确。双击标题栏最大化窗口后，用旧快照点击，返回 `target window moved or resized`。画图落笔未测。 |
| 3 遮挡与恢复 | 部分通过 | 记事本被使用者的浏览器窗口和另一个应用窗口挡住时，点击都被拒绝，并报告遮挡它的窗口，没有点到别人的窗口。用同一个 `request_id` 重发输入动作，返回首次的结果，文字没有输入第二次。noVNC 场景和断线重连未测。 |
| 4 租约与让出 | 部分通过 | 持有租约时移动真实鼠标，约 1 s 内让出（`physical_mouse_movement`）：租约结束，`session_epoch` 更换，之后的动作被拒绝。测试期间，使用者的键盘输入也两次触发了让出。提示条始终没有显示，见 I14。 |

## 第二轮新发现

| 编号 | 严重度 | 问题 |
| --- | --- | --- |
| I11 | 中 | CLI 每次调用都重新探测和校验 |
| I12 | 中 | GUI 计划任务固定指向安装时的 `rwd` 版本 |
| I13 | 低 | 其他小问题 |
| I14 | 高 | 租约提示条不显示，租约期间占满一个 CPU 核 |
| I15 | 高 | worker 在用户桌面上弹出控制台窗口 |
| I16 | 中 | 让出之后 MCP 无法继续操作 |
| I17 | 中 | 控件路径对不支持的控件也报告成功 |
| I18 | 中 | 不带坐标的 `key`、`type` 发往当前前台窗口 |
| I19 | 中 | 共享桌面上的动作流程问题 |

### I11 CLI 每次调用都重新探测和校验（中）

- **现象：** 不指定 `--rwd-bin` 时，每次 CLI 调用都先尝试 PATH 中的 `rwd`，失败后探测平台、校验远端哈希，再连接，一次调用共建立 5 次 SSH 连接。实测 `doctor` 每次 1.55–1.75 s；指定 `--rwd-bin` 时为 0.44–0.48 s。MCP 只在首次调用时付出这一开销。主机名无法解析时，客户端也会继续尝试引导。
- **位置：** `pkg/transport/ssh.go:205` 起的 `Dial`；`:216` 进入引导。
- **建议：** 控制端按主机缓存已引导的路径和哈希，下次直接使用，连接失败时再回退到引导。只有远端报告命令不存在时才进入引导；ssh 以 255 退出（连接、认证或解析失败）时直接返回 `E_CONNECT`。
- **验收：** 完成引导之后，不加 `--rwd-bin` 的 CLI 调用耗时与指定 `--rwd-bin` 时相当。

### I12 GUI 计划任务固定指向安装时的 `rwd` 版本（中）

- **现象：** `--install` 把当前可执行文件的路径写进计划任务（`internal/gui/worker_task_windows.go:39`），也就是带哈希的版本路径。桌面实测时，任务确实指向 `rwd-0a6376d174a8.exe`；升级之后的行为未实测。`rwd` 升级后，引导会上传新的 `rwd-<新哈希>.exe`，`serve` 已是新版，但 `gui.observe` 拉起的仍是旧版 worker。旧文件被删除时，`/Run` 返回成功，worker 却启动不了，4 秒后才报 "did not become reachable"（`:122`）。`worker.ping` 不返回版本（`internal/gui/worker.go:170`），`serve` 无法发现版本不一致。
- **建议：** `worker.ping` 返回版本和哈希。`serve` 发现不一致时结束旧 worker，用当前二进制重新注册任务；或者每次按需启动前，把任务更新为 `serve` 自身的路径。`doctor` 报告任务指向的二进制。
- **验收：** 注册任务后升级 `rwd`，`gui.observe` 拉起的 worker 与 `serve` 版本一致。

### I13 其他小问题（低）

- 拼接远端命令时，`--state-dir` 的值没有加引号（`pkg/transport/ssh.go:258`），路径含空格时会被拆开。
- 引导上传的旧版 `rwd-<hash>.exe` 不会清理，每个版本留一份。
- GBK 识别靠字节往返校验，单字节编码的文件也可能通过。例如 Latin-1 编码的 `Größe über` 会被识别为 GBK，读出 `Gr鲞e 黚er`（`internal/workspace/workspace.go:148`）。编辑仍在原字节上往返，不会损坏文件。可以考虑在工作区配置里允许指定编码。

### I14 租约提示条不显示，租约期间占满一个 CPU 核（高）

- **现象：** 持有租约时，在场的人看不到提示条。worker 确实建了提示条窗口 "Infini Remote Lease"：AI 自己的一次点击就被它判为遮挡。有租约时，worker 10 s 内用掉 9.39 s CPU；没有租约时为 0。原因是钩子线程的消息循环只调用 `GetMessageW`，没有 `TranslateMessage` 和 `DispatchMessageW`（`internal/gui/worker_windows.go:657`）。`WM_PAINT` 永远得不到处理，窗口画不出来；`GetMessageW` 反复取到同一条 `WM_PAINT`，线程空转。AI 拿到的截图里也看不到提示条。
- **建议：** 消息循环加上 `TranslateMessage` 和 `DispatchMessageW`。提示条写明 AI 正在操作、剩余时间和停止方式。修复后确认截图里是否包含提示条，并写进文档。
- **验收：** 持有租约时，在场的人能看到提示条；让出或到期后提示条消失。租约期间 worker 的 CPU 占用接近空闲水平。

### I15 worker 在用户桌面上弹出控制台窗口（高）

- **现象：** 计划任务拉起的 `rwd gui-worker` 是控制台程序，桌面上随之弹出一个终端窗口，显示 "rwd gui-worker listening on …"，并抢到前台。这会打扰在场的人；有人随手关掉这个窗口，worker 就退出了。
- **位置：** `internal/gui/worker_task_windows.go` 的任务定义直接运行 `rwd.exe gui-worker`。
- **建议：** worker 以 Windows GUI 子系统启动，不创建控制台。例如单独构建一个 `-H windowsgui` 的 worker 程序，或者让任务运行一个不显示窗口的启动器。日志写到状态目录。
- **验收：** 从 SSH 触发按需启动后，桌面上不出现新窗口，前台窗口不变。

### I16 让出之后 MCP 无法继续操作（中）

- **现象：** 让出之后，worker 拒绝所有动作，并提示重新取得租约，直到有人调用 `gui.lease_acquire`。但 MCP 没有租约相关的工具，只有 observe、act、wait（`cmd/rw/mcp.go:640` 起）；重新观察也无法解除让出，AI 只能停下。连不需要键鼠的 `set_text` 也被拒绝（`internal/gui/worker.go:377`）。实测中只能改用 CLI 的 `rw gui lease-acquire` 解除。
- **建议：** MCP 提供取得租约、释放租约和查询状态的工具，或者允许带新快照的动作重新申请租约。不动键鼠的控件动作不受让出影响。可以加一个冷却期：最近 N 秒内有真人输入时，拒绝重新取得租约。
- **验收：** 让出后，AI 只用 MCP 就能在冷却期过后重新观察并继续操作；让出期间，控件路径的动作仍可执行。

### I17 控件路径对不支持的控件也报告成功（中）

- **现象：** 对记事本工具栏所在的 XAML 容器窗口（`Microsoft.UI.Content.DesktopChildSiteBridge`）执行 `set_text`，返回 `delivered: true`、`mechanism: control_api`，回读的控件值也变成了写入的文字。但界面没有任何变化，前后截图的哈希相同：`WM_SETTEXT` 只改了容器窗口自己的标题（`internal/gui/worker_windows.go:425`）。另外，直接对编辑区 `WM_SETTEXT` 会绕过记事本自己的修改跟踪：标题没有出现表示未保存的 `*`，改用真实键盘输入后才出现，应用可能不认为文档被修改了。
- **建议：** 只对已知的编辑类控件（`Edit`、`RichEdit*` 等）使用 `WM_SETTEXT`，其他类型返回 `E_CAPABILITY_UNAVAILABLE`。不能只凭 `WM_SETTEXT` 的返回值判断写入成功。XAML、WPF 等界面改走 UI Automation（见 I4）。
- **验收：** 对 XAML 容器执行 `set_text` 时返回明确的不支持错误，不再报告成功。

### I18 不带坐标的 `key`、`type` 发往当前前台窗口（中，代码审阅，未实测）

- **现象：**
  - 不带坐标时，`key` 和 `type` 直接注入键盘输入（`internal/gui/worker.go:436`），不检查前台窗口是不是快照里的目标窗口。在场的人这时如果在用别的窗口，文字会打进对方正在用的窗口。
  - `sendNamedKey` 遇到不认识的键名，会把它当文字逐字输入（`internal/gui/worker_windows.go:1052`）。例如 `ctrl+s` 会输入 "ctrl+s" 这几个字符；也不支持组合键。
  - 为了避免把文字打进使用者的窗口，这一条没有实测。
- **建议：** 注入前检查前台窗口属于快照的目标窗口，不是则拒绝，并说明需要先切换焦点。不认识的键名返回 `E_INVALID_PARAMS`。支持 `ctrl+s` 这类组合键。
- **验收：** 目标窗口不在前台时，`key` 和 `type` 被拒绝，不发出任何输入；未知键名被拒绝。

### I19 共享桌面上的动作流程问题（中）

- **被拒绝的动作也会先取得租约。** 坐标动作在遮挡检查之前就取得租约（`internal/gui/worker.go:455`），所以一次被拒的点击也会启动 30 s 的租约和输入钩子。实测中，这样的租约被使用者的正常输入触发了让出。应先完成快照、遮挡等检查，再取得租约。
- **提示条挡住 AI 自己的目标。** 提示条固定在主屏顶部正中（`internal/gui/worker_windows.go:744`），正好盖在最大化窗口的标题栏和标签页上。实测中，双击最大化窗口的标题栏，被判为被 "Infini Remote Lease" 遮挡。遮挡检查应排除 worker 自己的窗口，提示条应设为鼠标可以穿透。
- **目标被完全挡住时无法继续。** 没有把窗口切到前台的动作。目标窗口被其他窗口完全盖住时，AI 只能停下；实测中需要使用者手动把记事本切到前台。可以考虑在持有租约、且最近没有真人输入时，允许把目标窗口切到前台。

## 首轮实测通过

| 项目 | 结果 |
| --- | --- |
| 构建与测试 | Windows 上 `go build`、`go vet` 通过；交叉编译 linux、darwin 通过；`go test ./...` 全部通过 |
| 引导上传 | 自动探测出 Windows，经 sftp 上传 `rwd`，用 certutil 校验哈希成功。随后的连接失败，见 I1 |
| 运行时托管 | `rwd serve` 在 SSH 断开后继续运行，位于 session 0，不在 SSH 的 Job Object 内 |
| 任务恢复 | 任务运行中断开 SSH、强杀 `rwd serve` 后重连，两个任务均正常完成，日志完整，退出码为 0 |
| 编辑 | CRLF、UTF-8 BOM、GBK 原始字节均保留。过期哈希返回 `E_CONFLICT` 及带行号的上下文；多处匹配返回 `E_NOT_UNIQUE`；`../` 与盘符路径返回 `E_OUTSIDE_WORKSPACE` |
| 构建与产物 | 远程 `go build` 成功；2.3 MB 产物下载 0.3 s，哈希一致；远程运行输出正确 |
| 上传 | 20 MB 文件 0.6 s，目标机 certutil 哈希一致 |
| 文件提交 | 每个路径加锁，经 `os.Root` 写临时文件；新建用 `MoveFileEx`，替换用 `ReplaceFileW`；结果不确定时报 `E_OUTCOME_UNKNOWN`，符合 P0 契约 |
| MCP | 14 个工具，参数定义合计约 5.9k 字符 |
| doctor | 如实报告 session 0、无 ripgrep、无 GUI worker |
| 单次 CLI 调用 | 约 300 ms。每次调用新建 SSH 连接；MCP 会话内复用连接 |

## 首轮问题清单

| 编号 | 严重度 | 问题 |
| --- | --- | --- |
| I1 | 阻断 | Windows 引导后连接失败 |
| I2 | 高 | 测试没有覆盖真实 SSH 和真实桌面 |
| I3 | 高 | 无法从远程启动桌面 worker |
| I4 | 中 | 控件路径只支持经典 Win32 子窗口 |
| I5 | 中 | 租约与让出未在真实桌面验证 |
| I6 | 中 | 调用之间不保持工作目录和临时环境变量 |
| I7 | 中 | 非 UTF-8 文本读取乱码 |
| I8 | 低 | 主机名参数未校验 |
| I9 | 低 | 连接失败的副作用状态不准确 |
| I10 | 低 | 其他小问题 |

### I1 Windows 引导后连接失败（阻断）

- **现象：** `rw` 自动上传 `rwd` 并通过哈希校验后，用 `.infini-remote/bin/rwd-<hash>.exe connect --stdio` 连接。cmd 把 `/bin/...` 当作开关，报 `'.infini-remote' is not recognized as an internal or external command`。Linux → Windows 无法开箱使用。手动传入 `--rwd-bin '.infini-remote\bin\rwd-<hash>.exe'` 可以绕过。
- **复现：** 目标机 PATH 中没有 `rwd`，执行 `rw --local-rwd-dir <dir> doctor <windows-host>`。
- **位置：** `pkg/transport/ssh.go:322` 生成正斜杠相对路径；`:227` 拼接远程命令时未加引号；`:218` 用该路径重连。
- **建议：** Windows 目标使用加双引号的反斜杠路径，或在探测阶段取得 `%USERPROFILE%` 后使用绝对路径。默认 shell 为 PowerShell 时，带引号的路径需要用 `&` 调用，一并处理。
- **验收：** 在默认 shell 分别为 cmd 和 PowerShell 的 Windows OpenSSH 上，从零引导到 `doctor` 成功。

### I2 测试没有覆盖真实 SSH 和真实桌面（高）

- **现象：** `test/e2e_test.go` 通过 `--direct-cmd` 在本机启动 `rwd connect --stdio`（`:39`、`:64`），不经过 ssh、sftp 和目标机 shell；"断线"只是换一个 `rw` 进程。`internal/gui/gui_windows_test.go:18` 起，在没有桌面时直接 `return` 并判为通过，从 SSH 运行测试时即是如此。I1 因此没有被发现。
- **建议：** 增加需要真实 sshd 的集成测试，可连本机 sshd，或用环境变量指定目标主机。覆盖引导、断开 SSH 后任务存活，以及 cmd、PowerShell 两种默认 shell。GUI 真机测试在没有桌面时应调用 `t.Skip`。
- **验收：** 测试报告能区分通过和跳过；至少有一条真实 SSH 用例能稳定复现并防止 I1 回归。

### I3 无法从远程启动桌面 worker（高）

- **现象：** GUI 能力依赖 `rwd gui-worker` 运行在用户桌面会话中。目前只能由人在桌面上手动启动（`internal/gui/manager.go:61` 的提示），没有从 SSH（session 0）拉起到交互会话的机制，无人在场时桌面操作不可用。
- **建议：** 评估以用户身份创建仅在用户登录时交互运行的计划任务，或在用户登录时自启动 worker。`doctor` 报告 worker 的状态和启动方式。
- **验收：** 从 SSH 发起 `gui.observe`，在没有人手动操作的情况下取得截图。

### I4 控件路径只支持经典 Win32 子窗口（中）

- **现象：** 控件通过 `EnumChildWindows` 枚举，动作使用 `WM_SETTEXT`、`BM_CLICK`（`internal/gui/worker_windows.go:416` 起），未使用 UI Automation。MFC 等经典 Win32 程序可用；WPF、WinUI、Qt、Electron 和 Windows 11 记事本基本拿不到控件，只能退回真实键鼠。截图使用 PrintWindow/BitBlt，未使用 Windows Graphics Capture。
- **建议：** 把 UI Automation 的 Invoke、Value 等控件模式作为不动键鼠的第一层。GPU 渲染窗口截图异常时评估 WGC。
- **验收：** 在 Windows 11 记事本上通过控件路径写入并回读文本，不触发真实键鼠。

### I5 租约与让出未在真实桌面验证（中）

- **现象：** 租约、底层鼠标和键盘钩子按注入标志区分真人输入、置顶提示条的代码都已实现，`internal/gui/gui_test.go` 用模拟后端覆盖。真实桌面上的行为没有验证。没有独立的急停热键，目前任意真人按键或明显的鼠标移动都会触发让出。
- **建议：** 按[桌面控制可行性评估](desktop-feasibility.md)首个验证的四项，在 james-win 桌面上实测。确认"任意真人输入即让出"能否替代急停热键，并写入需求。
- **验收：** 四项全部通过，结果记录在案。

### I6 调用之间不保持工作目录和临时环境变量（中）

- **现象：** [需求与价值](requirements.md) R4 要求工作目录和环境变量在调用之间保持。目前每次 `run` 新起一个 cmd：上一次执行 `cd data && set RWTEST=1`，下一次 cwd 回到工作区根目录，`RWTEST` 为空。工作区的 `setup_script`（如 vcvars）只执行一次并缓存，这部分已实现（`internal/core/env.go:19`）。
- **建议：** 二选一：提供可选的持久 shell 会话（每个工作区一个 PTY 或 ConPTY shell）；或者把"每次调用无状态，加工作区环境快照和 `cwd` 参数"明确写入 R4。
- **验收：** 按选定方案更新 R4，并有对应测试。

### I7 非 UTF-8 文本读取乱码（中）

- **现象：** GBK 文件读出时标为 `utf-8`，中文显示为替换字符。`internal/workspace/workspace.go:117` 的 `DetectAndDecode` 把非法 UTF-8 字节直接按 UTF-8 输出。编辑在原始字节上替换，原文不受损，但 AI 读不懂中文注释，也无法用含中文的 `old_text` 匹配。
- **建议：** 遇到非法 UTF-8 时尝试 GB18030 等常见编码并在结果中标明；编辑时把 `old_text`、`new_text` 按同一编码转换后在原始字节上替换；无法判断时返回 `encoding: unknown`，不静默替换。
- **验收：** GBK 文件读取显示正确中文；按中文 `old_text` 编辑后，其余字节不变。

### I8 主机名参数未校验（低）

- **现象：** CLI 和 MCP 的 `host` 直接作为 ssh 的位置参数（`pkg/transport/ssh.go:222`、`cmd/rw/mcp.go:55`），`-o…` 形式的值会被 ssh 当作选项。实测时，随后的远程命令因含空格被 ssh 当作主机名拒绝，目前无法利用。
- **建议：** 拒绝以 `-` 开头或含空白的主机名，或限定为 SSH 配置中的别名；在主机名前加 `--`。

### I9 连接失败的副作用状态不准确（低）

- **现象：** SSH 或握手失败统一报 `E_INTERNAL` 和 `side_effect_state: unknown`（`cmd/rw/main.go:162`），但此时请求还没有发出。
- **建议：** 握手前的失败使用独立错误码（如 `E_CONNECT`），副作用状态为 `none`，`retryable` 为 `true`。

### I10 其他小问题（低）

- `go.mod:3` 声明 `go 1.26.0`，james-win 安装的是 1.25.6，构建时会自动下载工具链。全部依赖都标为 `// indirect`，需要执行 `go mod tidy`。
- CLI 参数顺序不一致：`upload <local> <host> <workspace> <remote>`（`cmd/rw/cli.go:514`）与 `download <host> <workspace> <remote> <local>`（`:536`）。
- 任务结束且日志已读完时，最后一页的 `eof` 仍为 `false`，需要再读一次空页（`internal/core/server.go:877`）。
- 同一任务前后返回的 `pid` 不同（实测 74312 → 98972）。应固定语义，或分为 `shim_pid` 和 `child_pid`。
- `README.md:26` 仍写着"当前仓库是设计基线"。
- 实现代码尚未提交。

## 环境发现

- 用 `scp` 从 james-win 拉取数 MB 的文件时，被截断在 204800 字节；`sftp` 正常。`rwd` 引导使用 sftp 并校验哈希，没有受影响。
- james-win 的 SSH 会话位于 session 0，用户桌面位于 session 1。从 session 0 拉起桌面进程需要计划任务等机制，见 I3。

## 建议顺序

1. 确认 R4 的需求变更（I6）。
2. 修复会打扰在场的人的 I14、I15。
3. 修复 I16–I19，让 AI 能在共享桌面上可靠工作；再按 I4 引入 UI Automation。
4. 修复 I11、I12。
5. 在装有 Go 的控制端上，对默认 shell 分别为 cmd 和 PowerShell 的 Windows 目标跑通 `TestWindowsSSHBootstrapAndJobSurvival`，关闭 I2；补测画图落笔和 GUI 动作的断线重连。
6. 提交代码。
