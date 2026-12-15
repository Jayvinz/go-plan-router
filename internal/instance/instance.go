// Package instance 负责“一个实例 = 一个目录”的登记与发现。
//
// 多实例的核心约束不是端口，而是**状态不能共享**：两个进程用同一个
// metrics.db 会互相看到对方的请求、会话 id 会串号、面板上分不清是谁的数据。
// 所以每个实例把 pid / 端口 / 数据库路径写在自己目录下的 .instance.json，
// 启动时先看一眼：同目录已有活实例就拒绝启动，而不是让两个进程悄悄抢同一份
// 指标库（SQLite 允许这么干，但结果是两边的账混在一起）。
package instance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// FileName 是登记文件的名字。
const FileName = ".instance.json"

// Info 是一个实例的身份。全部是“给人看 + 给别的实例判断”的字段。
type Info struct {
	PID     int    `json:"pid"`
	Name    string `json:"name"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Dir     string `json:"dir"`
	DB      string `json:"db"`
	Started string `json:"started"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

// Path 返回某个目录下登记文件的路径。
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Load 读取登记文件；不存在或解析失败都返回 (nil, false)。
//
// 解析失败不报错：这个文件是辅助信息，坏了不该挡住启动。
func Load(dir string) (*Info, bool) {
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		return nil, false
	}
	var info Info
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, false
	}
	return &info, true
}

// Save 原子写入登记文件（先写临时文件再 rename）。
//
// 为什么必须原子：另一个实例可能正在读它。半写出来的 JSON 会被当成“没有
// 登记”，于是两个实例都可能认为自己独占这个目录。
func Save(dir string, info Info) error {
	raw, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := Path(dir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, Path(dir))
}

// Remove 删掉登记文件。只在确认内容还是自己的时候删，避免把新实例的登记
// 删掉（旧实例退出得比新实例启动慢的那种竞态）。
func Remove(dir string, pid int) {
	cur, ok := Load(dir)
	if !ok || cur.PID != pid {
		return
	}
	_ = os.Remove(Path(dir))
}

// Alive 判断登记里的进程是否还在。
func (i *Info) Alive() bool {
	if i == nil || i.PID <= 0 {
		return false
	}
	return PidAlive(i.PID)
}

// Describe 给端口占用报告用的一行摘要。
func (i *Info) Describe() string {
	if i == nil {
		return ""
	}
	return fmt.Sprintf("本程序实例 name=%s pid=%d dir=%s db=%s 启动于 %s (v%s)",
		i.Name, i.PID, i.Dir, i.DB, i.Started, i.Version)
}

// New 造一份登记；Started 用本地时间，方便直接读。
func New(name, host string, port int, dir, db, version string) Info {
	return Info{
		PID:     os.Getpid(),
		Name:    name,
		Host:    host,
		Port:    port,
		Dir:     dir,
		DB:      db,
		Started: time.Now().Format("2006-01-02 15:04:05"),
		Version: version,
	}
}
