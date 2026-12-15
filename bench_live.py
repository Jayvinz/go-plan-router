"""端到端并发压测 (走 HTTP, 不消耗上游额度, 需先启动 mock_upstream + proxy)。

用法: python bench_live.py --port 8788 --conc 1,4,8,16 --rounds 20
"""
import argparse
import json
import statistics
import threading
import time
import urllib.request

MSG = [{"role": "system", "content": "You are a coding agent." * 40},
       {"role": "user", "content": "请解释这段代码的作用。" * 60}]


def one(port: int, stream: bool, model: str, key: str = "x", timeout=120):
    body = json.dumps({"model": model, "messages": MSG,
                       "stream": stream, "max_tokens": 16}).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/chat/completions",
                                 data=body, headers={"Content-Type": "application/json",
                                                     "Authorization": "Bearer " + key})
    t = time.perf_counter()
    ttft = None
    with urllib.request.urlopen(req, timeout=timeout) as r:
        if stream:
            while True:
                line = r.readline()
                if not line:
                    break
                # 首字: 第一帧带内容 (含 reasoning_content) 的 data 行
                if ttft is None and line.startswith(b"data: ") and (
                        b'"content"' in line or b'"reasoning_content"' in line):
                    ttft = (time.perf_counter() - t) * 1000
        else:
            r.read()
    return (time.perf_counter() - t) * 1000, ttft


def run(port, conc, rounds, stream, model, key="x"):
    lat, ttfts, errs = [], [], 0
    barrier = threading.Barrier(conc)

    def w():
        nonlocal errs
        barrier.wait()
        for _ in range(rounds):
            try:
                el, tf = one(port, stream, model, key)
                lat.append(el)
                if tf is not None:
                    ttfts.append(tf)
            except Exception:
                errs += 1

    ths = [threading.Thread(target=w, daemon=True) for _ in range(conc)]
    t0 = time.perf_counter()
    for t in ths:
        t.start()
    for t in ths:
        t.join()
    wall = time.perf_counter() - t0
    n = len(lat)
    if not n:
        return None
    s = sorted(lat)
    return {
        "conc": conc, "stream": stream, "n": n, "err": errs,
        "rps": n / wall,
        "p50": statistics.median(s),
        "p95": s[min(n - 1, int(n * .95))],
        "ttft_p50": statistics.median(ttfts) if ttfts else None,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8788)
    ap.add_argument("--conc", default="1,4,8,16")
    ap.add_argument("--rounds", type=int, default=20)
    ap.add_argument("--stream", action="store_true", help="只测流式")
    ap.add_argument("--both", action="store_true", help="流式与非流式都测")
    ap.add_argument("--model", default="mock-model")
    ap.add_argument("--key", default="x",
                    help="下游访问口令 (= PROXY_ACCESS_KEYS 里配的那个)。"
                         "没启用鉴权时随便填; 打启用了鉴权的实例必须填对, "
                         "否则每个请求都是 401")
    a = ap.parse_args()

    modes = [True] if a.stream else ([True, False] if a.both else [False])
    print(f"target=127.0.0.1:{a.port}  rounds={a.rounds}  "
          f"key={'*' if a.key != 'x' else 'x'}\n")
    print(f"{'mode':<8}{'conc':>5}{'n':>6}{'err':>5}{'rps':>9}"
          f"{'p50ms':>9}{'p95ms':>9}{'ttft50':>9}")
    print("-" * 60)
    for stream in modes:
        for conc in [int(x) for x in a.conc.split(",")]:
            r = run(a.port, conc, a.rounds, stream, a.model, a.key)
            if not r:
                print(f"{'stream' if stream else 'json':<8}{conc:>5}  all failed")
                continue
            tf = f"{r['ttft_p50']:9.0f}" if r["ttft_p50"] else "        -"
            print(f"{'stream' if stream else 'json':<8}{conc:>5}{r['n']:>6}"
                  f"{r['err']:>5}{r['rps']:>9.1f}{r['p50']:>9.0f}"
                  f"{r['p95']:>9.0f}{tf}")


if __name__ == "__main__":
    main()
