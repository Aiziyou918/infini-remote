# macOS 菜单栏 App

在目标 Mac 上打开 **InfiniRemote.app**。菜单栏出现显示器图标后，点它可以查看桌面模式和权限。桌面使用期间，图标旁会显示「观察中」「控制中」「已暂停」或「已接管」。App 没有 Dock 图标。

**默认模式是独立桌面。** 在日常账户双击 App 不会让 Agent 操作当前桌面。「等待专用账户的独立登录」表示还需按[独立桌面指南](mac-desktop.md)建立专用账户的图形会话。菜单、提示条和快捷键作用于运行 App 的那个登录会话。若你已明确为同一路径的 App 登记了共享模式，双击会沿用原来的模式，菜单会显示「当前桌面」。

## 构建

在装有 Go 1.26 及以上版本和 macOS SDK 的 Mac 上，从仓库根目录运行以下命令。

```sh
./scripts/build-mac-app.sh
```

输出为 `bin/InfiniRemote.app`，支持 macOS 14 及以上。构建脚本只打包并验签，不启动 App、不登记服务、不改系统权限。请在首次授权前将 App 放到固定路径，例如 `/Applications/InfiniRemote.app`。

默认使用临时签名，适合本机试用。重新构建后，系统可能要求重新授权。需要稳定的签名身份时，设置 `MAC_SIGN_IDENTITY` 为钥匙串中可用的代码签名身份，再执行构建脚本。保持包标识符 `com.infini-remote.desktop` 和签名身份一致。脚本不做公证。

## 选择需要的权限

打开菜单，点相应权限进入「系统设置 → 隐私与安全性」。请在运行 App 的账户中操作。若列表中找不到 App，点菜单的「在访达中显示」，使用系统设置中的「+」添加它。系统版本不同，授权项名称可能略有不同。

| 任务 | 所需权限 |
| --- | --- |
| 通过 `controls_only` 读取可访问性控件和文本 | 辅助功能 |
| 通过 `controls_only` 执行 `invoke`、`set_text` | 辅助功能。直接调用控件不等待键鼠空闲，可用菜单、窗口按钮或快捷键暂停 |
| 获取截图或显示画面预览 | 录屏与系统录音。只读取控件时不会生成预览 |
| 从截图调用辅助功能控件 | 录屏与系统录音、辅助功能 |
| 使用键鼠、切换窗口或在桌面上打开浏览器 | 录屏与系统录音、辅助功能及系统允许的事件发送权限、输入监控 |

不授予录屏权限也可以打开 App 和使用纯控件模式。请在待命或暂停期间更改授权。若系统要求重启，请先结束本次使用，再从菜单退出并重新打开 App。

## 暂停与继续

- 正在使用桌面时，按 **⌃⌥⌘P**（Control + Option + Command + P）可以暂停。重复按键不会恢复控制。若快捷键被占用，菜单会提示不可用，仍可点菜单中的「暂停控制」、目标窗口上的「暂停 Agent」或提示条的「暂停」。
- 暂停会停止后续操作和预览，旧快照失效。已交给应用的操作仍可能完成。只有本机菜单或提示条上的「继续」才能恢复，接管后则点击「交还」。Agent 需要重新观察。
- 「结束本次使用」会关闭提示条并释放快捷键。下一次使用需要显式开始。结束后可以退出 App。若已登记按需启动，下一次桌面请求仍可启动它。
- 本机暂停或接管期间，同一服务的后续网页操作也会停止。普通文件操作和命令任务仍按原有权限执行。

## 连接与按需启动

App 内的 `Contents/MacOS/rwd` 同时提供命令行、服务端和图形工作进程。使用同一份可执行文件可避免版本和签名不一致。以下示例假设 App 位于 `/Applications`，SSH 别名 `mac-agent` 指向运行 App 的账户。

首次双击时，若没有登记服务，App 仅在本次运行期间提供独立桌面进程。若已有其他路径的登记，App 会显示原路径并停止启动，不会替换它。要在没有手动打开 App 时也能按需使用，先从菜单退出，再在目标账户的图形会话中执行以下命令。**安装命令会替换同一状态目录的原登记。**

```sh
RWD=/Applications/InfiniRemote.app/Contents/MacOS/rwd
"$RWD" gui-worker --install --desktop-mode isolated
```

在控制端使用同一路径连接。若目标账户已有旧版本的 `rwd serve` 正在运行，请先查看 `doctor` 的版本提示，按[升级说明](usage.md)处理。`doctor` 和 `gui status` 都不会按需启动图形工作进程。需要检查按需启动时，在独立桌面就绪后执行下面的 `begin`、`status` 和 `end`，将 `USAGE_ID` 换成 `begin` 返回的值。

```sh
RWD=/Applications/InfiniRemote.app/Contents/MacOS/rwd
rw --rwd-bin "$RWD" doctor mac-agent
rw --rwd-bin "$RWD" gui begin mac-agent
rw --rwd-bin "$RWD" gui status mac-agent
rw --rwd-bin "$RWD" gui end mac-agent --usage-id USAGE_ID
```

App 运行后再次执行 `doctor`，查看 `gui_controls`（读取控件）和 `gui_controls_input`（操作控件）。如果只授权纯控件模式，截图相关检查可能仍会显示警告。

仅在愿意让 Agent 操作当前桌面时，才在该账户本机执行 `"$RWD" gui-worker --install --desktop-mode shared`。共享模式可能移动指针或改变键盘焦点。用 `--desktop-mode isolated` 重新登记即可恢复独立模式。用 `"$RWD" gui-worker --uninstall` 移除按需启动。

双击启动使用当前账户的默认状态目录。配置了自定义 `--state-dir` 时，请向登记命令和连接命令都传入相同目录，让按需启动的进程显示自己的菜单。
