package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Level 决定一行日志在什么模式下可见。
//
//	LevelInfo  prod 也输出 —— 请求级结论、启动/退出
//	LevelDebug 仅 debug 输出 —— 逐阶段耗时、连接复用细节
//	LevelWarn  两种模式都输出 —— 值得看一眼但不一定是 bug
//	LevelError 两种模式都输出 —— 失败
//
// ERROR 无论什么模式都落盘：排障时最需要的信息恰恰不能因为“生产模式要
// 精简”而被丢掉。
type Level int

const (
	LevelInfo Level = iota
	LevelDebug
	LevelWarn
	LevelError
)

func (lv Level) String() string {
	switch lv {
	case LevelDebug:
		return "debug"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	}
	return "info"
}

// RotatingLog 是带大小上限与份数上限的日志文件。
//
// 轮转策略：达到 maxBytes 时 app.log -> app.log.1 -> app.log.2 ...，
// 超出的最旧一份直接删除。总占用上限约 maxBytes * (backups + 1)。
//
// 为什么必须有上限：这个代理是常驻进程，用户会连着挂几天。一轮对话产生
// 一行诊断日志，加上 debug 模式下的逐阶段耗时，不设上限会一直长，直到把
// 磁盘写满 —— 而写满磁盘的后果是 SQLite 也写不进去。
type RotatingLog struct {
	path      string
	maxBytes  int64
	backups   int
	mu        sync.Mutex
	f         *os.File
	size      int64
	Rotations int64
}

// OpenLog 以追加方式打开日志。进程重启不该把已有日志截断，否则“重启前的
// 现场”就丢了。
func OpenLog(path string, maxBytes int64, backups int) (*RotatingLog, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
	}
	l := &RotatingLog{path: path, maxBytes: maxBytes, backups: backups}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *RotatingLog) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	l.f = f
	if st, err := f.Stat(); err == nil {
		l.size = st.Size()
	} else {
		l.size = 0
	}
	return nil
}

func (l *RotatingLog) rotate() {
	if l.f != nil {
		_ = l.f.Close()
	}
	// 从最旧的开始，先删再加，避免中间状态占额外空间。
	if l.backups > 0 {
		oldest := fmt.Sprintf("%s.%d", l.path, l.backups)
		_ = os.Remove(oldest)
	}
	for i := l.backups - 1; i > 0; i-- {
		src := fmt.Sprintf("%s.%d", l.path, i)
		dst := fmt.Sprintf("%s.%d", l.path, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	if l.backups > 0 {
		_ = os.Rename(l.path, l.path+".1")
	} else {
		// 不留备份 = 直接清空
		_ = os.Remove(l.path)
	}
	l.Rotations++
	_ = l.open()
}

// Write 写一行（自带换行）。任何异常都不能影响请求。
func (l *RotatingLog) Write(line string) {
	if l == nil {
		return
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		line += "\n"
	}
	n := int64(len(line))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	if l.maxBytes > 0 && l.size+n > l.maxBytes {
		l.rotate()
	}
	if _, err := l.f.WriteString(line); err == nil {
		l.size += n
	}
}

// Close 关掉文件句柄。
func (l *RotatingLog) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

// Path 返回日志路径（横幅用）。
func (l *RotatingLog) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Logger 同时往控制台与文件写。
//
// 一把锁保证一行不被另一个 goroutine 的行切开 —— 并发流式请求下没有锁的
// 话日志会出现半行拼接，事后根本没法读。
type Logger struct {
	mu    sync.Mutex
	file  *RotatingLog
	Out   *os.File
	Debug bool
}

// New 造一个 logger。file 可以为 nil（只输出到控制台）。
func New(file *RotatingLog, debug bool) *Logger {
	return &Logger{file: file, Out: os.Stdout, Debug: debug}
}

// Discard 返回一个什么都不输出的 logger（测试用）。
//
// 为什么需要它: 缓存诊断每轮都会打一行 [CACHE]，在测试里会淹没断言失败信息。
func Discard() *Logger { return &Logger{} }

// Emit 按级别输出一行。
func (l *Logger) Emit(line string, lv Level) {
	if lv == LevelDebug && !l.Debug {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.file.Write(time.Now().Format("01-02 15:04:05") + " " + line)
	}
	if l.Out != nil {
		_, _ = l.Out.WriteString(line + "\n")
	}
}

func (l *Logger) Info(format string, a ...any)   { l.Emit(fmt.Sprintf(format, a...), LevelInfo) }
func (l *Logger) Debugf(format string, a ...any) { l.Emit(fmt.Sprintf(format, a...), LevelDebug) }
func (l *Logger) Warn(format string, a ...any)   { l.Emit(fmt.Sprintf(format, a...), LevelWarn) }
func (l *Logger) Error(format string, a ...any)  { l.Emit(fmt.Sprintf(format, a...), LevelError) }

// Raw 只写控制台，不加时间戳，也不落文件 —— 启动横幅用。
func (l *Logger) Raw(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Out != nil {
		_, _ = l.Out.WriteString(line + "\n")
	}
}

// ToFile 只落文件，不写控制台。
//
// 给那些"已经用 Raw 印给用户看了，但还想留一份档"的行用。直接调 Error 会把
// 同一条失败信息在终端打两遍 —— 而且第二遍还带着时间戳，看起来像发生了两次。
func (l *Logger) ToFile(line string) {
	if l == nil || l.file == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.file.Write(time.Now().Format("01-02 15:04:05") + " " + line)
}

// Close 关闭底层文件。
func (l *Logger) Close() {
	if l.file != nil {
		l.file.Close()
	}
}
