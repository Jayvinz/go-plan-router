package main

import (
	"encoding/binary"
	"flag"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestAutostartFileBytesWindowsUTF16LE(t *testing.T) {
	content := "' go-plan-router 开机自启\r\n' 实例: 中文目录\r\nSet sh = CreateObject(\"WScript.Shell\")\r\n"
	raw := autostartFileBytes("windows", content)
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xFE {
		t.Fatal("Windows .vbs 应写 UTF-16LE BOM（WSH 不认 UTF-8 中文）")
	}
	units := make([]uint16, (len(raw)-2)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2+i*2:])
	}
	if got := string(utf16.Decode(units)); got != content {
		t.Fatalf("UTF-16LE 解码不一致: %q", got)
	}
	if got := string(autostartFileBytes("linux", content)); !strings.HasPrefix(got, "' go-plan-router") {
		t.Fatal("非 Windows 平台应保持 UTF-8")
	}
}

func TestAutostartContentWindowsDoesNotDoubleBackslashes(t *testing.T) {
	dir := `D:\数据\proxy`
	content := autostartContent("windows", "go-plan-router-default",
		`D:\应用\go-plan-router.exe`, dir,
		[]string{"--dir", dir, "--name", "中文实例"})
	if strings.Contains(content, `\\`) {
		t.Fatalf("VBScript 不认反斜杠转义，路径不能写成双反斜杠:\n%s", content)
	}
	if !strings.Contains(content, `sh.CurrentDirectory = "D:\数据\proxy"`) {
		t.Fatalf("CurrentDirectory 应为单个反斜杠的 VBScript 字面量:\n%s", content)
	}
	if !strings.Contains(content, `""中文实例""`) {
		t.Fatalf("命令行里的引号应按 VBScript 规则写成双引号:\n%s", content)
	}
}

func TestLegacyAutostartLabel(t *testing.T) {
	if got := legacyAutostartLabel("中文 实例"); got != "simple-llm-router-default" {
		t.Fatalf("旧版 label 应沿用原规则生成: %q", got)
	}
	if got := legacyAutostartLabel("Prod"); got != "simple-llm-router-prod" {
		t.Fatalf("旧版 label 应沿用原规则生成: %q", got)
	}
}

func TestApplyAutostartEnv(t *testing.T) {
	t.Setenv("PORT", "46222")
	t.Setenv("HOST", "0.0.0.0")
	fs := flag.NewFlagSet("autostart", flag.ContinueOnError)
	port := fs.Int("port", 45104, "")
	host := fs.String("host", "127.0.0.1", "")
	_ = fs.Parse(nil)
	applyAutostartEnv(fs, port, host)
	if *port != 46222 || *host != "0.0.0.0" {
		t.Fatalf("未显式传参时应从 .env/PORT/HOST 取默认值: %d %q", *port, *host)
	}

	fs2 := flag.NewFlagSet("autostart", flag.ContinueOnError)
	port2 := fs2.Int("port", 45104, "")
	host2 := fs2.String("host", "127.0.0.1", "")
	_ = fs2.Parse([]string{"--port", "47000", "--host", "127.0.0.1"})
	applyAutostartEnv(fs2, port2, host2)
	if *port2 != 47000 || *host2 != "127.0.0.1" {
		t.Fatalf("显式参数不该被环境覆盖: %d %q", *port2, *host2)
	}
}

func TestAutostartNamePrefersFlagThenEnvThenDir(t *testing.T) {
	dir := filepath.Join("数据", "proxy")
	t.Setenv("PROXY_NAME", "prod")
	t.Setenv("PROXY_INSTANCE_NAME", "")
	if got := autostartName("", dir); got != "prod" {
		t.Fatalf("应优先 PROXY_NAME: %q", got)
	}
	if got := autostartName("cli-name", dir); got != "cli-name" {
		t.Fatalf("显式 --name 优先: %q", got)
	}
	t.Setenv("PROXY_NAME", "")
	t.Setenv("PROXY_INSTANCE_NAME", "inst2")
	if got := autostartName("", dir); got != "inst2" {
		t.Fatalf("应退回 PROXY_INSTANCE_NAME: %q", got)
	}
	t.Setenv("PROXY_INSTANCE_NAME", "")
	if got := autostartName("", dir); got != "proxy" {
		t.Fatalf("否则应取目录名: %q", got)
	}
}
