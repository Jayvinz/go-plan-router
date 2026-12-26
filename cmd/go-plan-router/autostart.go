package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Jayvinz/go-plan-router/internal/config"
	"github.com/Jayvinz/go-plan-router/internal/instance"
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
		fmt.Fprintln(os.Stderr, "用法: go-plan-router autostart install|status|uninstall [--dir 目录] [--name 名字] [--port 端口]")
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
	// 未显式传参时跟着 .env / 环境变量走：之前 HOST 固定写死 127.0.0.1，
	// .env 里声明 HOST=0.0.0.0 + 口令的部署注册自启后被悄悄绑回回环；
	// 实例名同理，要认 PROXY_NAME。
	applyAutostartEnv(fs, port, host)
	*name = autostartName(*name, d)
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

	label := "go-plan-router-" + sanitize(*name)
	path, err := autostartPath(label)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[autostart] %v\n", err)
		return 1
	}
	// 更名前的 label。旧版注册的启动项还在原地，不处理的话升级后它会继续
	// 拉起旧 exe（或指向已删除的路径），而新命令只认新 label 查不到它。
	legacyLabel := legacyAutostartLabel(*name)
	legacyPath, legacyErr := autostartPath(legacyLabel)
	if legacyErr != nil {
		legacyPath = ""
	}

	switch action {
	case "install":
		if legacyPath != "" {
			removed, err := removeAutostartFile(runtime.GOOS, legacyLabel, legacyPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[autostart] 移除旧版注册失败: %v\n", err)
				return 1
			}
			if removed {
				fmt.Printf("[autostart] 已移除旧版注册: %s\n", legacyPath)
			}
		}
		body := autostartContent(runtime.GOOS, label, exe, d, unitArgs)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "[autostart] 目录创建失败: %v\n", err)
			return 1
		}
		if err := os.WriteFile(path, autostartFileBytes(runtime.GOOS, body), 0o644); err != nil {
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
		_, statErr := os.Stat(path)
		registered := statErr == nil
		legacyRegistered := legacyPath != "" && fileExists(legacyPath)
		if legacyRegistered {
			fmt.Printf("[autostart] 发现旧版注册: %s (运行 autostart install 迁移, 或 autostart uninstall 移除)\n", legacyPath)
		}
		if !registered {
			if !legacyRegistered {
				fmt.Printf("[autostart] 未注册 (找不到 %s)\n", path)
				return 1
			}
			return 0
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
		removedAny := false
		for _, item := range []struct{ label, path string }{
			{label, path},
			{legacyLabel, legacyPath},
		} {
			if item.path == "" {
				continue
			}
			removed, err := removeAutostartFile(runtime.GOOS, item.label, item.path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[autostart] 删除失败: %v\n", err)
				return 1
			}
			if removed {
				fmt.Printf("[autostart] 已移除 %s\n", item.path)
				removedAny = true
			}
		}
		if !removedAny {
			fmt.Printf("[autostart] 未注册 (找不到 %s)\n", path)
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "[autostart] 未知动作: %s (应为 install/status/uninstall)\n", action)
	return 2
}

// applyAutostartEnv 在未显式传 --port / --host 时，从环境（.env 已被
// LoadDotEnv 读进环境）取 PORT / HOST，与程序主配置保持一致。
func applyAutostartEnv(fs *flag.FlagSet, port *int, host *string) {
	if !isFlagSet(fs, "port") {
		if env := strings.TrimSpace(os.Getenv("PORT")); env != "" {
			if v, err := strconv.Atoi(env); err == nil {
				*port = v
			}
		}
	}
	if !isFlagSet(fs, "host") {
		if env := strings.TrimSpace(os.Getenv("HOST")); env != "" {
			*host = env
		}
	}
}

// autostartName 决定实例名：显式 --name > PROXY_NAME/PROXY_INSTANCE_NAME > 目录名。
func autostartName(flagVal, dir string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return v
	}
	for _, k := range []string{"PROXY_NAME", "PROXY_INSTANCE_NAME"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return filepath.Base(dir)
}

// autostartFileBytes 把启动器内容编码成目标平台需要的形式。
//
// Windows Script Host 读取 .vbs 时按系统 ANSI 代码页或 UTF-16 BOM 解码，
// 直接写 UTF-8 会让含中文目录 / 实例名的脚本乱码甚至语法错误；带 BOM 的
// UTF-16LE 是 WSH 原生支持的 Unicode 编码。其他平台（systemd / launchd）
// 本来就是 UTF-8。
func autostartFileBytes(goos, content string) []byte {
	if goos != "windows" {
		return []byte(content)
	}
	units := utf16.Encode([]rune(content))
	buf := make([]byte, 2+len(units)*2)
	buf[0], buf[1] = 0xFF, 0xFE // UTF-16LE BOM
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[2+i*2:], u)
	}
	return buf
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

// legacyAutostartLabel 是更名前（simple-llm-router 时代）使用的自启 label，
// 只用于查找并清理旧版注册的启动项。
func legacyAutostartLabel(name string) string {
	return "simple-llm-router-" + sanitize(name)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// removeAutostartFile 停用并删除一个自启项；文件不存在时什么都不做，返回 false。
func removeAutostartFile(goos, label, path string) (bool, error) {
	if !fileExists(path) {
		return false, nil
	}
	if msg := autostartDeactivate(goos, label, path); msg != "" {
		fmt.Println("[autostart] " + msg)
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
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
		//
		// 这里不能用 Go 的 %q：它会把反斜杠写成 \\，而 VBScript 不认反斜杠
		// 转义，路径就会带着双反斜杠（Windows 上多数情况能容忍，但遇到网络
		// 路径 / 引号参数就是坏路径）。VBScript 字符串里只把双引号写成 ""。
		parts := make([]string, 0, len(args)+1)
		parts = append(parts, windowsArg(exe))
		for _, a := range args {
			parts = append(parts, windowsArg(a))
		}
		winCmd := strings.Join(parts, " ")
		return fmt.Sprintf(`' go-plan-router 开机自启 (由 autostart install 生成)
' 实例: %s
Set sh = CreateObject("WScript.Shell")
sh.CurrentDirectory = %s
sh.Run %s, 0, False
`, label, vbsQuote(dir), vbsQuote(winCmd))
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
Description=go-plan-router (%s)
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

// windowsArg 给 Windows 命令行参数加引号；引号本身按 Windows 规则转义。
func windowsArg(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// vbsQuote 把任意字符串变成 VBScript 字符串字面量（双引号写成 ""）。
func vbsQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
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
