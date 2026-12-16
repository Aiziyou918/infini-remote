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
    [DllImport("wtsapi32.dll")] static extern bool WTSGetChildSessionId(out uint session);
    [DllImport("wtsapi32.dll")] static extern bool WTSIsChildSessionsEnabled(out bool enabled);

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

    [STAThread]
    static void Main() {
        Application.EnableVisualStyles();
        try {
            uint console = WTSGetActiveConsoleSessionId();
            if (console == 0 || console == UInt32.MaxValue)
                throw new InvalidOperationException("没有可用的控制台桌面。");
            if ((uint)Process.GetCurrentProcess().SessionId != console) {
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
                    if (worker.WaitForExit(3600) && worker.ExitCode != 0)
                        throw new InvalidOperationException("无法连接子会话。请检查主窗口、状态目录和是否已有 worker。");
                }
                return;
            }
            bool enabled;
            if (!WTSIsChildSessionsEnabled(out enabled) || !enabled)
                throw new InvalidOperationException("此电脑尚未启用 Windows 子会话。未更改系统设置。");
            using (var host = new InfiniSession()) Application.Run(host);
        } catch (Exception ex) {
            MessageBox.Show(ex.Message, "Infini Remote", MessageBoxButtons.OK, MessageBoxIcon.Warning);
        }
    }

    InfiniSession() {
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
        tray.DoubleClick += delegate { Reveal(); };
        tray.ContextMenu = new ContextMenu();
        tray.ContextMenu.MenuItems.Add("查看子会话", delegate { Reveal(); });
        tray.ContextMenu.MenuItems.Add("停止并断开", delegate { Close(); });
        tray.Visible = true;
        timer.Interval = 250;
        timer.Tick += delegate {
            uint id = 0;
            bool valid = WTSGetActiveConsoleSessionId() == parent && (int)view.Client.Connected == 1 &&
                         WTSGetChildSessionId(out id) && id != 0 && id != parent && id != UInt32.MaxValue;
            child = valid ? id : 0;
            lastTick = Environment.TickCount;
            status.Text = !valid ? "等待 Windows 确认子会话…" : linked ?
                "子会话已连接 · 关闭窗口即可停止 Agent 桌面操作" :
                "请在下方桌面中打开同一份 InfiniSession.exe，启动子会话 worker";
        };
        Shown += delegate {
            try {
                view.Connect(1440, 900);
                timer.Start();
                new Thread(ServeWorker) { IsBackground = true }.Start();
            } catch (Exception ex) {
                MessageBox.Show(this, ex.Message, "无法建立子会话");
                Close();
            }
        };
        FormClosing += delegate {
            stopping = true;
            child = 0;
            timer.Stop();
            tray.Dispose();
            try { if ((int)view.Client.Connected == 1) view.Client.Disconnect(); } catch (COMException) {}
        };
    }

    void Reveal() {
        Show();
        WindowState = FormWindowState.Normal;
        Activate();
    }

    // Advertise the parent and child only while the local RDP control is live.
    // Stall, disconnect, fast user switching or host exit invalidate the worker.
    void ServeWorker() {
        var acl = new PipeSecurity();
        acl.SetAccessRuleProtection(true, false);
        acl.AddAccessRule(new PipeAccessRule(sid, PipeAccessRights.FullControl, AccessControlType.Allow));
        while (!stopping) {
            try {
                using (var pipe = new NamedPipeServerStream("infini-session-" + sid.Value,
                    PipeDirection.InOut, 1, PipeTransmissionMode.Byte, PipeOptions.None, 1024, 1024, acl)) {
                    pipe.WaitForConnection();
                    uint id = child;
                    using (var writer = new BinaryWriter(pipe)) {
                        while (!stopping && id != 0 && id == child && unchecked((uint)(Environment.TickCount - lastTick)) < 1500) {
                            writer.Write(parent);
                            writer.Write(id);
                            writer.Flush();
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
