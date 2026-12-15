package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Jayvinz/opencode-go-proxy/internal/config"
	"github.com/Jayvinz/opencode-go-proxy/internal/instance"
)

// autostartMain 注册 / 查看 / 移除开机自启。
//
// 三个平台各自的机制：systemd 用户单元（Linux）、launchd agent（macOS）、
// 启动文件夹里的 .vbs（Windows）。都不需要管理员权限，也不需要编译。
//
// 为什么要把 --dir 与 --port 写进服务定义：多实例场景下"当前目录"是身份，
// 而服务启动时的工作目录不一定是用户当时所在的那个 —— 不写死就会出现
// "手动跑在 A 端口、服务却起在 B 端口"这种最难排查的情形。
func autostartMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "用法: opencode-go-proxy autostart install|status|uninstall [--dir 目录] [--name 名字] [--port 端口]")
		return 2
	}
	action := args[0]
	fs := flag.NewFlagSet("autostart", flag.ExitOnError)
	dir := fs.String("dir", "", "实例目录 (默认当前目录)")
	name := fs.String("name", "", "实例名 (默认目录名)")
	port := fs.Int("port", config.DefaultPort, "监听端口")
	host := fs.String("host", config.DefaultHost, "监听地址")
	logFile := fs.String("log-file", "", "日志路径 (建议指定，自启没有控制台)")
	_ = fs.Parse(args[1:])

	d := config.PrescanDir([]string{"--dir", *dir})
	if *dir == "" {
		d = config.PrescanDir(nil)
	}
	config.LoadDotEnv(d)
	if *name == "" {
		*name = filepath.Base(d)
	}
	if env := strings.TrimSpace(os.Getenv("PORT")); env != "" && !isFlagSet(fs, "port") {
		fmt.Sscanf(env, "%d", port)
	}
	// 绑到非回环地址又没有访问口令 = 把额度送给整个网段。这条不商量。
	if !isLoopback(*host) && strings.TrimSpace(os.Getenv("PROXY_ACCESS_KEYS")) == "" {
		fmt.Fprintf(os.Stderr, "[autostart] 拒绝安装: 监听地址是 %s 但没有配置 PROXY_ACCESS_KEYS\n", *host)
		fmt.Fprintln(os.Stderr, "[autostart] 任何能访问该端口的人都会用你的 key 花你的额度")
		fmt.Fprintln(os.Stderr, "[autostart] 想仅本机使用就加 --host 127.0.0.1")
		return 1
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[autostart] 拿不到自身路径: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	unitArgs := []string{"--dir", d, "--name", *name,
		"--port", fmt.Sprintf("%d", *port), "--host", *host}
	if *logFile != "" {
		unitArgs = append(unitArgs, "--log-file", *logFile)
	} else {
		// 自启没有控制台，日志不落盘等于什么都看不到。
		unitArgs = append(unitArgs, "--log-file", filepath.Join(d, "cache.log"))
	}

	label := "opencode-go-proxy-" + sanitize(*name)
	path, err := autostartPath(label)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[autostart] %v\n", err)
		return 1
	}

	switch action {
	case "install":
		body := autostartContent(runtime.GOOS, label, exe, d, unitArgs)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "[autostart] 目录创建失败: %v\n", err)
			return 1
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "[autostart] 写入失败: %v\n", err)
			return 1
		}
		fmt.Printf("[autostart] 已注册: %s\n", path)
		fmt.Printf("[autostart]   实例目录 %s\n", d)
		fmt.Printf("[autostart]   监听     %s:%d\n", *host, *port)
		if msg := autostartActivate(runtime.GOOS, label, path); msg != "" {
			fmt.Println("[autostart] " + msg)
		}
		return 0
	case "status":
		if _, err := os.Stat(path); err != nil {
			fmt.Printf("[autostart] 未注册 (找不到 %s)\n", path)
			return 1
		}
		fmt.Printf("[autostart] 已注册: %s\n", path)
		if info, ok := instance.Load(d); ok {
			state := "已退出 (登记文件残留, 下次启动会被覆盖)"
			if info.Alive() {
				state = fmt.Sprintf("运行中 pid=%d port=%d 启动于 %s", info.PID, info.Port, info.Started)
			}
			fmt.Printf("[autostart] 实例状态: %s\n", state)
		} else {
			fmt.Println("[autostart] 实例状态: 无登记 (未运行过, 或已正常退出)")
		}
		return 0
	case "uninstall":
		if msg := autostartDeactivate(runtime.GOOS, label, path); msg != "" {
			fmt.Println("[autostart] " + msg)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "[autostart] 删除失败: %v\n", err)
			return 1
		}
		fmt.Printf("[autostart] 已移除 %s\n", path)
		return 0
	}
	fmt.Fprintf(os.Stderr, "[autostart] 未知动作: %s (应为 install/status/uninstall)\n", action)
	return 2
}

func isFlagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func isLoopback(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	}
	return false
}

// sanitize 把实例名压成能安全放进文件名 / 单元名的形式。
func sanitize(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '-')
		}
	}
	s := strings.Trim(string(out), "-")
	if s == "" {
		s = "default"
	}
	return s
}

func autostartPath(label string) (string, error) {
	switch runtime.GOOS {
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return "", fmt.Errorf("APPDATA 未设置")
		}
		return filepath.Join(appData, "Microsoft", "Windows", "Start Menu",
			"Programs", "Startup", label+".vbs"), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "LaunchAgents",
			"com."+label+".plist"), nil
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config", "systemd", "user", label+".service"), nil
	}
}

func autostartContent(goos, label, exe, dir string, args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = fmt.Sprintf("%q", a)
	}
	cmdline := fmt.Sprintf("%q %s", exe, strings.Join(quoted, " "))
	switch goos {
	case "windows":
		// .vbs 而不是 .cmd: cmd 窗口会闪一下并且关掉就停服；vbs 用 Run(...,0)
		// 隐藏启动，且不依赖用户登录后手动点。
		return fmt.Sprintf(`' opencode-go-proxy 开机自启 (由 autostart install 生成)
' 实例: %s
Set sh = CreateObject("WScript.Shell")
sh.CurrentDirectory = %q
sh.Run "%s", 0, False
`, label, dir, strings.ReplaceAll(cmdline, `"`, `""`))
	case "darwin":
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>com.`)
		sb.WriteString(label)
		sb.WriteString(`</string>
  <key>ProgramArguments</key><array>
`)
		sb.WriteString("    <string>" + xmlEscape(exe) + "</string>\n")
		for _, a := range args {
			sb.WriteString("    <string>" + xmlEscape(a) + "</string>\n")
		}
		sb.WriteString(`  </array>
  <key>WorkingDirectory</key><string>` + xmlEscape(dir) + `</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><false/>
</dict></plist>
`)
		return sb.String()
	default:
		return fmt.Sprintf(`[Unit]
Description=opencode-go-proxy (%s)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, label, dir, cmdline)
	}
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

func autostartActivate(goos, label, path string) string {
	switch goos {
	case "windows":
		return "下次登录 Windows 时自动启动 (立即启动请直接运行那个 .vbs)"
	case "darwin":
		out, err := exec.Command("launchctl", "load", "-w", path).CombinedOutput()
		if err != nil {
			return fmt.Sprintf("launchctl load 失败 (%v): %s", err, strings.TrimSpace(string(out)))
		}
		return "已通过 launchctl 加载"
	default:
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		out, err := exec.Command("systemctl", "--user", "enable", "--now", label+".service").CombinedOutput()
		if err != nil {
			return fmt.Sprintf("systemctl 启用失败 (%v): %s", err, strings.TrimSpace(string(out)))
		}
		return "已 enable --now"
	}
}

func autostartDeactivate(goos, label, path string) string {
	switch goos {
	case "windows":
		return ""
	case "darwin":
		out, err := exec.Command("launchctl", "unload", "-w", path).CombinedOutput()
		if err != nil {
			return fmt.Sprintf("launchctl unload 失败 (可忽略): %s", strings.TrimSpace(string(out)))
		}
		return "已 unload"
	default:
		out, err := exec.Command("systemctl", "--user", "disable", "--now", label+".service").CombinedOutput()
		if err != nil {
			return fmt.Sprintf("systemctl 停用失败 (可忽略): %s", strings.TrimSpace(string(out)))
		}
		return "已 disable --now"
	}
}
