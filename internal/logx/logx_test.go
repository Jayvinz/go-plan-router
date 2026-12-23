package logx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return string(b)
}

func TestRotationKeepsBackupsWithinLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	const maxBytes = 32
	rl, err := OpenLog(path, maxBytes, 2)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	for i := 0; i < 30; i++ {
		rl.Write("0123456789")
	}
	rl.Close()

	if rl.Rotations == 0 {
		t.Fatal("超过上限后应发生轮转")
	}
	for _, p := range []string{path, path + ".1", path + ".2"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("应存在 %s: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("backups=2 不应留下 .3: %v", err)
	}
	for _, p := range []string{path, path + ".1", path + ".2"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > maxBytes {
			t.Fatalf("%s 大小 %d 超过上限 %d", filepath.Base(p), st.Size(), maxBytes)
		}
	}
	if got := readFile(t, path); !strings.Contains(got, "0123456789") {
		t.Fatalf("当前日志应含最新写入: %q", got)
	}
}

func TestRotationZeroBackupsClearsOldLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rl, err := OpenLog(path, 12, 0)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	rl.Write("one\n")
	rl.Write("two\n")
	rl.Write("three\n")
	rl.Close()

	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("backups=0 不应留备份文件: %v", err)
	}
	if got := readFile(t, path); got != "three\n" {
		t.Fatalf("backups=0 轮转后应只剩最新内容, 得到 %q", got)
	}
	if rl.Rotations == 0 {
		t.Fatal("应发生轮转")
	}
}

func TestNoMaxBytesNeverRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rl, err := OpenLog(path, 0, 2)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	line := strings.Repeat("x", 100)
	for i := 0; i < 20; i++ {
		rl.Write(line)
	}
	rl.Close()
	if rl.Rotations != 0 {
		t.Fatalf("maxBytes=0 不应轮转, rotations=%d", rl.Rotations)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("maxBytes=0 不应产生备份: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() < 2000 {
		t.Fatalf("文件应持续增长, 实际 %d 字节", st.Size())
	}
}

func TestReopenAppendsExistingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rl, err := OpenLog(path, 1<<20, 2)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	rl.Write("first")
	rl.Close()

	rl, err = OpenLog(path, 1<<20, 2)
	if err != nil {
		t.Fatalf("重新 OpenLog: %v", err)
	}
	rl.Write("second")
	rl.Close()

	got := readFile(t, path)
	if !strings.Contains(got, "first") || !strings.Contains(got, "second") {
		t.Fatalf("重开日志不应截断已有内容: %q", got)
	}
}
