package instance

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveLoadRemove(t *testing.T) {
	dir := t.TempDir()
	info := New("inst1", "127.0.0.1", 45104, dir, filepath.Join(dir, "metrics.db"), "6.0.0")
	info.URL = "http://127.0.0.1:45104"
	if err := Save(dir, info); err != nil {
		t.Fatal(err)
	}
	// 原子写：不能留下临时文件
	if _, err := os.Stat(Path(dir) + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("临时文件应被 rename 掉")
	}

	got, ok := Load(dir)
	if !ok {
		t.Fatal("应能读回登记")
	}
	if got.Name != "inst1" || got.Port != 45104 || got.Dir != dir {
		t.Fatalf("登记内容不对: %+v", got)
	}
	if !got.Alive() {
		t.Fatal("刚写入的登记，PID 就是本进程，应判活")
	}
	if describe := got.Describe(); describe == "" {
		t.Fatal("Describe 不该为空")
	}

	// 用别人的 PID 删，不能删掉 —— 旧实例退出得比新实例启动慢时，这条保护
	// 决定新实例的登记会不会被误删。
	Remove(dir, os.Getpid()+1)
	if _, ok := Load(dir); !ok {
		t.Fatal("PID 不匹配时不该删除登记")
	}
	Remove(dir, os.Getpid())
	if _, ok := Load(dir); ok {
		t.Fatal("PID 匹配时应删除登记")
	}
}

func TestLoadMissingOrBroken(t *testing.T) {
	dir := t.TempDir()
	if _, ok := Load(dir); ok {
		t.Fatal("不存在的登记应返回 false")
	}
	// 半写 / 坏文件当成"没有登记"：它是辅助信息，坏了不该挡住启动
	if err := os.WriteFile(Path(dir), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Load(dir); ok {
		t.Fatal("坏文件应返回 false")
	}
}

func TestAliveZeroPID(t *testing.T) {
	info := &Info{PID: 0}
	if info.Alive() {
		t.Fatal("PID 为 0 应判死")
	}
	if (*Info)(nil).Alive() {
		t.Fatal("nil 应判死")
	}
}
