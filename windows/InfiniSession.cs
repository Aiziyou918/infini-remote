// Build with the .NET Framework 4.8 compiler. No credentials or remote
// server address are accepted. The ActiveX control must confirm child mode.
using System;
using System.Diagnostics;
using System.Drawing;
using System.IO;
using System.IO.Pipes;
using System.Runtime.InteropServices;
using System.Security.AccessControl;
using System.Security.Principal;
using System.Threading;
using System.Windows.Forms;

[ComImport, Guid("302D8188-0052-4807-806A-362B628F9AC5"),
 InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
interface IMsRdpExtendedSettings {
    void Set([MarshalAs(UnmanagedType.BStr)] string key, [In, MarshalAs(UnmanagedType.Struct)] ref object value);
    [return: MarshalAs(UnmanagedType.Struct)]
    object Get([MarshalAs(UnmanagedType.BStr)] string key);
}

sealed class ChildControl : AxHost {
    public ChildControl() : base("8B918B82-7985-4C24-89DF-C33AD2BBFBCD") {}
    public dynamic Client { get { return GetOcx(); } }

    public void Connect(int width, int height) {
        var ext = (IMsRdpExtendedSettings)GetOcx();
        object enable = true;
        ext.Set("ConnectToChildSession", ref enable);
        if (!Object.Equals(ext.Get("ConnectToChildSession"), true))
            throw new InvalidOperationException("系统未确认子会话，已取消连接。");

        dynamic client = Client;
        client.Server = "localhost";
        // The local child connection needs CredSSP on this control. Do not
        // set credentials or change the computer's RDP policy.
        client.AdvancedSettings7.EnableCredSspSupport = true;
        client.DesktopWidth = width;
        client.DesktopHeight = height;
        client.SecuredSettings2.KeyboardHookMode = 0;
        client.SecuredSettings2.AudioRedirectionMode = 2;
        client.AdvancedSettings6.RedirectClipboard = false;
        client.AdvancedSettings6.RedirectDrives = false;
        client.AdvancedSettings6.RedirectPrinters = false;
        client.AdvancedSettings6.RedirectSmartCards = false;
        client.AdvancedSettings6.EnableAutoReconnect = false;
        client.AdvancedSettings6.SmartSizing = true;
        client.Connect();
    }
}

sealed class InfiniSession : Form {
    [DllImport("kernel32.dll")] static extern uint WTSGetActiveConsoleSessionId();
    [DllImport("wtsapi32.dll", SetLastError = true)] static extern bool WTSGetChildSessionId(out uint session);
    [DllImport("wtsapi32.dll")] static extern bool WTSIsChildSessionsEnabled(out bool enabled);
    [DllImport("wtsapi32.dll", EntryPoint = "WTSQuerySessionInformationW")]
    static extern bool QuerySession(IntPtr server, uint id, int field, out IntPtr buffer, out uint length);
    [DllImport("wtsapi32.dll")] static extern void WTSFreeMemory(IntPtr buffer);

    static bool ActiveSession(uint id) {
        const int connectionState = 8, active = 0;
        IntPtr data;
        uint size;
        if (id == 0 || !QuerySession(IntPtr.Zero, id, connectionState, out data, out size)) return false;
        try { return size >= 4 && Marshal.ReadInt32(data) == active; }
        finally { WTSFreeMemory(data); }
    }

    readonly uint parent = (uint)Process.GetCurrentProcess().SessionId;
    readonly ChildControl view = new ChildControl();
    readonly System.Windows.Forms.Timer timer = new System.Windows.Forms.Timer();
    readonly NotifyIcon tray = new NotifyIcon();
    readonly Label status = new Label();
    readonly SecurityIdentifier sid = WindowsIdentity.GetCurrent().User;
    volatile uint child;
    volatile bool linked;
    volatile bool stopping;
    volatile int lastTick;
    readonly bool automatic;
    volatile bool startingWorker;
    DateTime retryAfter;
    int attempts;

    [STAThread]
    static int Main(string[] args) {
        bool trayMode = args.Length == 1 && args[0] == "--tray";
        bool workerMode = args.Length == 1 && args[0] == "--child-worker";
        if (args.Length > 0 && !trayMode && !workerMode) return 2;
        Application.EnableVisualStyles();
        try {
            uint console = WTSGetActiveConsoleSessionId();
            if (console == 0 || console == UInt32.MaxValue)
                throw new InvalidOperationException("没有可用的控制台桌面。");
            uint current = (uint)Process.GetCurrentProcess().SessionId;
            if (current != console && !trayMode) {
                // The Go worker verifies the actual child ID before opening IPC.
                string dir = AppDomain.CurrentDomain.BaseDirectory;
                string options = "gui-worker --child --background";
                string config = Path.Combine(dir, "state-dir.txt");
                if (File.Exists(config)) {
                    string state = File.ReadAllText(config).Trim();
                    if (state.Length == 0 || !Path.IsPathRooted(state))
                        throw new InvalidOperationException("state-dir.txt 应包含状态目录的绝对路径。");
                    options += " --state-dir-base64 " + Convert.ToBase64String(
                        System.Text.Encoding.UTF8.GetBytes(state)).TrimEnd('=').Replace('+','-').Replace('/','_');
                }
                using (var worker = Process.Start(new ProcessStartInfo(Path.Combine(dir, "rwd.exe"), options) {
                    UseShellExecute = false, CreateNoWindow = true
                })) {
                    if (workerMode) {
                        worker.WaitForExit();
                        return worker.ExitCode;
                    }
                    if (worker.WaitForExit(3600) && worker.ExitCode != 0)
                        throw new InvalidOperationException("无法连接子会话。请检查主窗口、状态目录和是否已有 worker。");
                }
                return 0;
            }
            if (workerMode || current != console || !ActiveSession(current)) return 1;
            bool enabled;
            if (!WTSIsChildSessionsEnabled(out enabled) || !enabled)
                throw new InvalidOperationException("此电脑尚未启用 Windows 子会话。未更改系统设置。");
            bool first;
            using (var instance = new Mutex(false, @"Local\InfiniSession-" + WindowsIdentity.GetCurrent().User.Value, out first)) {
                if (!first) throw new InvalidOperationException("子会话已运行。请双击托盘图标查看。");
                using (var host = new InfiniSession(trayMode)) Application.Run(host);
            }
            return Environment.ExitCode;
        } catch (Exception ex) {
            if (!trayMode && !workerMode)
                MessageBox.Show(ex.Message, "Infini Remote", MessageBoxButtons.OK, MessageBoxIcon.Warning);
            return 1;
        }
    }

    protected override bool ShowWithoutActivation { get { return automatic; } }

    InfiniSession(bool trayMode) {
        automatic = trayMode;
        if (automatic) {
            ShowInTaskbar = false;
            Opacity = 0;
        }
        Text = "Infini Remote  ·  Windows 子会话";
        StartPosition = FormStartPosition.CenterScreen;
        ClientSize = new Size(Math.Min(1280, Screen.PrimaryScreen.WorkingArea.Width - 80),
                              Math.Min(810, Screen.PrimaryScreen.WorkingArea.Height - 100));
        var top = new Panel { Dock = DockStyle.Top, Height = 44, Padding = new Padding(10, 6, 10, 6) };
        status.Dock = DockStyle.Fill;
        status.TextAlign = ContentAlignment.MiddleLeft;
        status.Text = "正在连接本机子会话…";
        var hide = new Button { Dock = DockStyle.Right, Width = 120, Text = "转到后台" };
        hide.Click += delegate { Hide(); };
        top.Controls.Add(status);
        top.Controls.Add(hide);
        view.Dock = DockStyle.Fill;
        Controls.Add(view);
        Controls.Add(top);
        tray.Icon = SystemIcons.Application;
        tray.Text = "Infini Remote · 双击查看子会话";
        tray.ContextMenu = new ContextMenu();
        InitTray();
        tray.Visible = true;
        timer.Interval = 250;
        timer.Tick += delegate { Tick(); };
        Shown += delegate {
            new Thread(ServeWorker) { IsBackground = true }.Start();
            new Thread(ServeDemand) { IsBackground = true }.Start(DemandPipe());
            timer.Start();
            if (automatic) Hide();
            else OpenLocal();
        };
        FormClosing += delegate(object sender, FormClosingEventArgs e) {
            if (e.CloseReason == CloseReason.UserClosing && (connecting || connectedId != 0)) {
                e.Cancel = true;
                RequestRelease(true);
                Hide();
                return;
            }
            stopping = true;
            child = 0;
            timer.Stop();
            tray.Dispose();
        };
    }

    readonly string modeFile = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, "session-mode.txt");
    string mode;
    bool connecting, owned, release, exitAfterRelease, suppressAlways;
    uint connectedId;
    volatile byte policy = (byte)'K';
    volatile int workerState;
    DateTime started, nextAttempt, nextUU;
    bool uuConflict;
    readonly MenuItem modes = new MenuItem("子会话模式");
    readonly MenuItem info = new MenuItem("待机") { Enabled = false };

    static string StateDir() {
        var config = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, "state-dir.txt");
        string path = File.Exists(config) ? File.ReadAllText(config).Trim() :
            (Environment.GetEnvironmentVariable("RWD_STATE_DIR") ??
             Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "infini-remote"));
        if (!Path.IsPathRooted(path)) throw new InvalidDataException("需要绝对状态路径");
        return Path.GetFullPath(path);
    }

    string DemandPipe() {
        string path = StateDir();
        if (path.Length > Path.GetPathRoot(path).Length) path = path.TrimEnd('\\');
        using (var hash = System.Security.Cryptography.SHA256.Create()) {
            var bytes = hash.ComputeHash(System.Text.Encoding.UTF8.GetBytes(path.ToLowerInvariant()));
            return "infini-remote-" + sid.Value + "-" + BitConverter.ToString(bytes, 0, 6).Replace("-", "").ToLowerInvariant() + "-gui-demand";
        }
    }

    void InitTray() {
        mode = File.Exists(modeFile) ? File.ReadAllText(modeFile).Trim() : "auto";
        if (!SessionPolicy.Valid(mode)) mode = "off";
        tray.ContextMenu.MenuItems.Add(info);
        foreach (var option in new [] { "auto", "always", "manual", "off" }) {
            string value = option;
            var item = new MenuItem(value, delegate {
                if (connecting || connectedId != 0) {
                    SetStatus("请先安全注销子会话，再切换模式");
                    return;
                }
                try {
                    File.WriteAllText(modeFile, value);
                    mode = value;
                    suppressAlways = false;
                    foreach (MenuItem other in modes.MenuItems) other.Checked = other.Text == mode;
                    SetStatus("待机");
                } catch (Exception) { SetStatus("无法保存模式"); }
            });
            item.Checked = mode == option;
            modes.MenuItems.Add(item);
        }
        tray.ContextMenu.MenuItems.Add(modes);
        tray.ContextMenu.MenuItems.Add("启动或查看子会话", delegate { OpenLocal(); });
        tray.ContextMenu.MenuItems.Add("安全注销子会话", delegate { RequestRelease(false); });
        tray.ContextMenu.MenuItems.Add("退出托盘", delegate { Close(); });
        tray.DoubleClick += delegate { OpenLocal(); };
        SetStatus("待机");
    }

    void SetStatus(string value) {
        string text = mode + " · " + value;
        if (status.Text == text) return;
        status.Text = info.Text = text;
        tray.Text = "Infini Remote · " + text.Substring(0, Math.Min(45, text.Length));
    }

    void RequestRelease(bool exit) {
        suppressAlways = true;
        if (!connecting && connectedId == 0) { SetStatus("待机"); return; }
        release = true;
        exitAfterRelease = exit;
        SetStatus("正在等待安全注销");
    }

    void OpenLocal() {
        if (mode == "off") { SetStatus("请先切换模式"); return; }
        if (workerState == 'S') { SetStatus("正在验证注销"); return; }
        release = exitAfterRelease = false;
        policy = (byte)'K';
        if (!connecting && connectedId != 0 && (int)view.Client.Connected == 0) {
            uint id;
            if (!WTSGetChildSessionId(out id) || id != connectedId) {
                SetStatus("无法确认原子会话，请在 Windows 中检查");
                return;
            }
            connectedId = 0;
        }
        if (!connecting && connectedId == 0) {
            // A local user can inspect a previously disconnected desktop.
            // Merely reconnecting never transfers automatic logoff ownership.
            StartConnection(true);
        }
        Reveal();
    }

    byte StartConnection(bool local) {
        if (stopping || mode == "off") return (byte)'D';
        if (release || parent != WTSGetActiveConsoleSessionId() || !ActiveSession(parent)) return (byte)'E';
        if (connecting || connectedId != 0) return (byte)'A';
        if (!local && mode == "manual") return (byte)'M';
        uint existing;
        bool found = WTSGetChildSessionId(out existing);
        const int notFound = 1168;
        bool fresh = existing == UInt32.MaxValue && (found || Marshal.GetLastWin32Error() == notFound);
        if (!fresh && (!found || existing == 0 || existing == parent)) {
            SetStatus("无法确认子会话状态，已取消启动");
            return (byte)'E';
        }
        if (!fresh && !local) {
            SetStatus("发现已有子会话，请本机检查");
            return (byte)'R';
        }
        try {
            if ((int)view.Client.Connected != 0) return (byte)'E';
            connecting = true;
            owned = fresh;
            started = DateTime.UtcNow;
            suppressAlways = false;
            workerState = 0;
            uuConflict = false;
            SetStatus("正在连接");
            view.Connect(1440, 900);
            return (byte)'A';
        } catch (Exception) {
            connecting = owned = false;
            SetStatus("连接失败，请检查桌面和系统设置");
            return (byte)'E';
        }
    }

    void Finished() {
        child = connectedId = 0;
        policy = (byte)'K';
        connecting = owned = release = uuConflict = false;
        workerState = 0;
        nextAttempt = DateTime.UtcNow.AddSeconds(10);
        if (exitAfterRelease || !automatic) { Close(); return; }
        Hide();
        SetStatus("子会话已注销，待机");
    }

    void Tick() {
        var now = DateTime.UtcNow;
        if (!connecting && connectedId == 0) {
            if (mode == "always" && !suppressAlways && now >= nextAttempt) {
                nextAttempt = now.AddSeconds(30);
                StartConnection(false);
            }
            return;
        }
        uint id;
        bool found = WTSGetChildSessionId(out id) && id != 0 && id != UInt32.MaxValue && id != parent;
        int state = (int)view.Client.Connected;
        bool valid = found && state == 1 && parent == WTSGetActiveConsoleSessionId() &&
                     ActiveSession(parent) && ActiveSession(id);
        if (connecting && valid) {
            connectedId = id;
            connecting = false;
        }
        if (connectedId != 0 && state == 0) {
            // Disconnect can precede completion of a sign-out. Only report
            // success after Windows no longer reports the previous session.
            if (SessionGone(connectedId)) { Finished(); return; }
            child = 0;
            SetStatus("连接已断开，子会话仍在，请本机检查");
            return;
        }
        if (connecting && !valid && state == 0 && (now - started).TotalSeconds > 35) {
            connecting = owned = release = false;
            SetStatus("连接超时，请在本机检查");
            return;
        }
        valid = valid && connectedId == id;
        if (child != (valid ? id : 0)) {
            attempts = 0;
            retryAfter = DateTime.MinValue;
        }
        child = valid ? id : 0;
        lastTick = Environment.TickCount;
        if (!valid) { SetStatus("等待 Windows 确认子会话"); return; }
        if (now >= nextUU) {
            nextUU = now.AddSeconds(4);
            uuConflict = SessionPolicy.MisplacedUU(parent);
        }
        policy = SessionPolicy.Policy(mode, owned, Visible, release, uuConflict);
        if (linked) attempts = 0;
        // During sign-out Windows tears down the worker before ActiveX
        // disconnects. Do not schedule another worker into a dying session.
        if (automatic && !linked && workerState != 'S' && !startingWorker && now >= retryAfter) {
            startingWorker = true;
            attempts = Math.Min(attempts + 1, 4);
            retryAfter = now.AddSeconds(attempts < 3 ? 8 : 60);
            ThreadPool.QueueUserWorkItem(delegate { StartWorker(id); });
        }
        if (workerState == 'F') {
            release = exitAfterRelease = false;
            owned = false;
            SetStatus("注销被取消，请在子会话内保存并注销");
        } else if (workerState == 'S') SetStatus("正在验证注销");
        else if (workerState == 'W') SetStatus("有输入、窗口或后台工作，暂缓注销");
        else if (uuConflict) SetStatus("UU 会话冲突，请保存工作并安全注销");
        else if (release) SetStatus("等待使用结束后注销");
        else if (!linked) SetStatus("等待子会话 worker");
        else SetStatus(owned ? "已连接" : "已接管旧会话，仅手动注销");
    }

    static bool SessionGone(uint id) {
        IntPtr buffer;
        int count;
        if (!WTSEnumerateSessions(IntPtr.Zero, 0, 1, out buffer, out count)) return false;
        try {
            int stride = Marshal.SizeOf(typeof(SessionInfo));
            for (int i = 0; i < count; i++)
                if ((uint)Marshal.ReadInt32(buffer, i * stride) == id) return false;
            return count > 0;
        } finally { WTSFreeMemory(buffer); }
    }

    [StructLayout(LayoutKind.Sequential)]
    struct SessionInfo { public uint id; public IntPtr name; public int state; }
    [DllImport("wtsapi32.dll", EntryPoint="WTSEnumerateSessionsW")]
    static extern bool WTSEnumerateSessions(IntPtr server, int reserved, int version, out IntPtr data, out int count);

    static int ReadCommand(NamedPipeServerStream pipe) {
        byte[] data = new byte[1];
        var read = pipe.ReadAsync(data, 0, 1);
        try { return read.Wait(3000) && read.Result == 1 ? data[0] : -1; }
        catch (AggregateException) { return -1; }
    }

    void ServeDemand(object name) {
        while (!stopping) {
            try {
                using (var pipe = new NamedPipeServerStream((string)name, PipeDirection.InOut, 1,
                    PipeTransmissionMode.Byte, PipeOptions.Asynchronous, 1024, 1024, PipeACL())) {
                    pipe.WaitForConnection();
                    if (ReadCommand(pipe) != 'W') continue;
                    byte response = (byte)Invoke(new Func<byte>(delegate {
                        return SessionPolicy.Demand(mode, connecting || connectedId != 0, release, uuConflict);
                    }));
                    if (response == 'P') {
                        bool busy = SessionPolicy.ProbeUU(parent);
                        response = (byte)Invoke(new Func<byte>(delegate {
                            if (busy) { SetStatus("UU 可能正在远控，暂停创建"); return (byte)'U'; }
                            return StartConnection(false);
                        }));
                    }
                    pipe.WriteByte(response);
                }
            } catch (IOException) { Thread.Sleep(100); }
              catch (InvalidOperationException) { return; }
        }
    }

    void Reveal() {
        Opacity = 1;
        Show();
        WindowState = FormWindowState.Normal;
        Activate();
    }

    // Run only the companion installed next to this host, in the session
    // confirmed by the live control. The worker also checks the pipe heartbeat.
    void StartWorker(uint id) {
        try {
            dynamic scheduler = Activator.CreateInstance(Type.GetTypeFromProgID("Schedule.Service", true));
            scheduler.Connect();
            dynamic task = scheduler.GetFolder(@"\").GetTask("Infini Remote Gemini Child Worker");
            dynamic actions = task.Definition.Actions;
            if (actions.Count != 1) return;
            dynamic action = actions.Item(1);
            if (!String.Equals((string)action.Path, Application.ExecutablePath, StringComparison.OrdinalIgnoreCase)
                || (string)action.Arguments != "--child-worker") return;
            if (stopping || linked || workerState == 'S' || child != id || !ActiveSession(parent) || !ActiveSession(id) || parent != WTSGetActiveConsoleSessionId()) return;
            const int useSessionId = 4;
            task.RunEx(null, useSessionId, (int)id, null);
        } catch (ArgumentException) {
            // RunEx can return E_INVALIDARG during logon before Task Scheduler
            // can target this session. The COM binder maps it to ArgumentException.
            // Leave the tray host alive and retry only the verified child.
        } catch (COMException) {
            // A missing or unavailable task leaves manual startup available.
        } finally {
            startingWorker = false;
        }
    }

    // Advertise the parent and child only while the local RDP control is live.
    // Stall, disconnect, fast user switching or host exit invalidate the worker.
    PipeSecurity PipeACL() {
        var acl = new PipeSecurity();
        acl.SetAccessRuleProtection(true, false);
        acl.AddAccessRule(new PipeAccessRule(sid, PipeAccessRights.FullControl, AccessControlType.Allow));
        return acl;
    }

    [DllImport("kernel32.dll")]
    static extern bool GetNamedPipeClientSessionId(Microsoft.Win32.SafeHandles.SafePipeHandle pipe, out uint session);

    void ServeWorker() {
        var acl = PipeACL();
        while (!stopping) {
            try {
                using (var pipe = new NamedPipeServerStream("infini-session-v2-" + sid.Value,
                    PipeDirection.InOut, 1, PipeTransmissionMode.Byte, PipeOptions.Asynchronous, 1024, 1024, acl)) {
                    pipe.WaitForConnection();
                    uint id = child;
                    uint clientSession;
                    if (!GetNamedPipeClientSessionId(pipe.SafePipeHandle, out clientSession) || clientSession != id) continue;
                    using (var writer = new BinaryWriter(pipe)) {
                        while (!stopping && id != 0 && id == child && unchecked((uint)(Environment.TickCount - lastTick)) < 1500) {
                            writer.Write(parent);
                            writer.Write(id);
                            writer.Write(policy);
                            writer.Flush();
                            int response = ReadCommand(pipe);
                            if (response < 0) break;
                            workerState = response;
                            linked = true;
                            Thread.Sleep(250);
                        }
                    }
                }
            } catch (IOException) {
                Thread.Sleep(200);
            } finally {
                linked = false;
            }
        }
    }
}


// Keep policy independent of ActiveX for deterministic tests.
static class SessionPolicy {
    public static bool Valid(string mode) {
        return mode == "auto" || mode == "always" || mode == "manual" || mode == "off";
    }

    public static byte Demand(string mode, bool running, bool release, bool conflict) {
        if (!Valid(mode) || mode == "off") return (byte)'D';
        if (conflict) return (byte)'U';
        if (release) return (byte)'E';
        if (running) return (byte)'A';
        if (mode == "manual") return (byte)'M';
        return (byte)'P';
    }

    public static byte Policy(string mode, bool owned, bool visible, bool release, bool conflict) {
        if (release) return (byte)'L';
        if (mode == "auto" && owned && !visible) return (byte)(conflict ? 'U' : 'A');
        return (byte)'K';
    }

    public static bool MisplacedUU(uint console) {
        foreach (string name in new [] { "GameViewerServer", "GameViewerHealthd" }) {
            foreach (var p in Process.GetProcessesByName(name)) {
                using (p) {
                    try { if (p.SessionId != console) return true; }
                    catch (InvalidOperationException) { return true; }
                    catch (System.ComponentModel.Win32Exception) { return true; }
                }
            }
        }
        return false;
    }

    // The UU service and TCP listeners also run at idle. Look for sustained
    // output from the server, not the presence of the desktop client.
    static bool Sample(uint console, out uint pid, out ulong bytes) {
        pid = 0;
        bytes = 0;
        if (MisplacedUU(console)) return false;
        using (var query = new System.Management.ManagementObjectSearcher(
            "SELECT ProcessId, SessionId, WriteTransferCount FROM Win32_Process WHERE Name='GameViewerServer.exe'"))
        using (var rows = query.Get()) {
            foreach (var row in rows) using (row) {
                if (pid != 0 || (uint)row["SessionId"] != console || row["WriteTransferCount"] == null) return false;
                pid = (uint)row["ProcessId"];
                bytes = Convert.ToUInt64(row["WriteTransferCount"]);
            }
        }
        return pid != 0;
    }

    public static bool Busy(uint before, uint after, ulong start, ulong end) {
        return before == 0 || before != after || end < start || end - start >= 16384;
    }

    public static bool ProbeUU(uint console) {
        try {
            bool running = false;
            foreach (string name in new [] { "GameViewerServer", "GameViewerService", "GameViewerHealthd" })
                foreach (var p in Process.GetProcessesByName(name)) using (p) { running = true; }
            if (!running) return false;
            uint before, after;
            ulong start, end;
            if (!Sample(console, out before, out start)) return true;
            Thread.Sleep(1250);
            return !Sample(console, out after, out end) || Busy(before, after, start, end);
        } catch (Exception) { return true; } // Never guess idle when UU cannot be queried.
    }
}
