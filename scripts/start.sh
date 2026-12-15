# ============================================================
#  opencode-go-proxy 一键启动 (macOS / Linux)
#
#  用法:
#    ./scripts/start.sh                 # 当前目录就是实例目录
#    ./scripts/start.sh --port 45204
#
#  首次使用先构建:
#    go build -o opencode-go-proxy ./cmd/opencode-go-proxy
#  再准备配置: 实例目录放一份 .env, 内容参考 .env.example
#
#  这个脚本只做三件事: 找到二进制、切到脚本旁边那个目录、把参数原样传过去。
#  读 .env、解析默认值、绑端口全都由程序自己做 —— 自启和双击走的是同一条
#  路径, 所以行为不会因为"用脚本起的还是直接双击"而不同。
# ============================================================
set -eu

cd "$(dirname "$0")/.."

BIN="${PROXY_BIN:-./opencode-go-proxy}"
if [ ! -x "$BIN" ]; then
    # 没构建过就试着构建一次。go 不在 PATH 里时给一句能照做的提示，而不是
    # 让用户对着 "No such file or directory" 猜。
    if command -v go >/dev/null 2>&1; then
        echo "[info] 没有找到 $BIN, 正在构建…"
        go build -o opencode-go-proxy ./cmd/opencode-go-proxy
    else
        echo "错误: 找不到 $BIN, 也没有 go 可用" >&2
        echo "      请先安装 Go 1.26+ 并执行:" >&2
        echo "      go build -o opencode-go-proxy ./cmd/opencode-go-proxy" >&2
        exit 1
    fi
fi

exec "$BIN" "$@"
