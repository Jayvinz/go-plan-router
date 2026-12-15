package config

import (
	"os"
	"path/filepath"
	"strings"
)

// LoadDotEnv 把实例目录下的 .env 读进进程环境。
//
// 为什么这件事必须由程序自己做，而不是只交给 scripts/start.sh / start.bat：
// 开机自启（Windows 启动项 / systemd 用户单元 / launchd agent）都是**直接
// 执行二进制**，不经过任何启动脚本。曾经踩过：自启的服务正常起来、
// /health 返回 200，但没读到 key，于是每个请求都 503 —— 界面上看是
// “服务在跑”，实际完全不可用。把加载放进程序本身，所有启动路径（双击、
// 脚本、自启、容器）就只有一份逻辑。
//
// 已存在的环境变量优先，不覆盖：命令行 / 系统环境是用户当下的显式意图，
// .env 只是默认值。反过来的话，想临时覆盖端口就得先改文件。
//
// 解析规则保守，只做 shell 风格的最小子集：
//
//	KEY=value        空格包起来的引号会剥掉
//	export KEY=value 前缀忽略
//	# 开头           注释
//
// 值里的 # 不当作注释：口令里出现 # 很常见，截断它会造成一个“看起来设对了
// 但永远对不上”的鉴权故障。
//
// PROXY_NO_DOTENV=1 时不读：集成测试会以临时目录为 cwd 启动二进制，而开发
// 机器上同一个目录可能躺着生产 .env，里面的 PROXY_ACCESS_KEYS 会让本该
// “不带口令也应放行”的用例全部 401。
func LoadDotEnv(dir string) map[string]string {
	if os.Getenv("PROXY_NO_DOTENV") != "" {
		return map[string]string{}
	}
	path := filepath.Join(dir, ".env")
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	loaded := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimLeft(line[len("export "):], " \t")
		}
		eq := strings.Index(line, "=")
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && val[0] == val[len(val)-1] && (val[0] == '\'' || val[0] == '"') {
			val = val[1 : len(val)-1]
		}
		if key == "" {
			continue
		}
		loaded[key] = val
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return loaded
}

// EnvFirst 返回第一个非空环境变量的值。
//
// 通用名（UPSTREAM_*）写在前面，老名（OPENCODE_*）写在后面：两者都配时以
// 通用名为准；老用户只设了 OPENCODE_* 时行为不变。
func EnvFirst(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// IsTruthy / IsFalsy 只认明确的取值。空串既不算真也不算假 —— 调用方要能
// 区分“没设”和“设成 0”。
func IsTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func IsFalsy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}
