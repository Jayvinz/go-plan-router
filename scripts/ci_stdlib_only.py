#!/usr/bin/env python3
"""Fail if any project file imports something outside the standard library.

The whole point of this proxy is that it runs anywhere Python runs, with no
`pip install` step. A single stray `import requests` would break that promise
silently for everyone who clones the repo, so CI enforces it.

Run locally:
    python scripts/ci_stdlib_only.py
"""
import ast
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent

FILES = [
    "proxy.py",
    "analyze_cache.py",
    "bench.py",
    "bench_live.py",
    "mock_upstream.py",
    "mock_cache_upstream.py",
    "scripts/ci_stdlib_only.py",
    "scripts/ci_e2e_cache.py",
    "scripts/ci_gbk_stdout.py",
    "scripts/ci_access_key.py",
    "scripts/ci_upstream_proxy.py",
    "scripts/ci_upstream_resilience.py",
    "scripts/ci_pagination.py",
    "scripts/ci_key_pool.py",
    "scripts/ci_logging.py",
    "scripts/ci_dotenv.py",
    "scripts/ci_port_busy.py",
    "scripts/ci_money_format.py",
    "scripts/ci_cache_diag.py",
    "scripts/ci_lineage_hint.py",
    "scripts/ci_conv_key.py",
    "scripts/ci_session_spool.py",
    "scripts/ci_request_tags.py",
    "scripts/autostart.py",
    "scripts/ci_autostart.py",
]

# sys.stdlib_module_names is 3.10+. Older interpreters (the CI matrix includes
# 3.8) need an explicit allowlist or this check itself would crash.
_FALLBACK = {
    "__future__", "abc", "argparse", "ast", "asyncio", "base64", "binascii",
    "bisect", "builtins", "bz2", "calendar", "cmath", "codecs", "collections",
    "concurrent", "contextlib", "copy", "csv", "ctypes", "datetime", "decimal",
    "difflib", "email", "enum", "errno", "fcntl", "fnmatch", "fractions",
    "ftplib", "functools", "gc", "getpass", "gettext", "glob", "gzip",
    "hashlib", "heapq", "hmac", "html", "http", "imaplib", "importlib",
    "inspect", "io", "ipaddress", "itertools", "json", "keyword", "linecache",
    "locale", "logging", "lzma", "math", "mimetypes", "msvcrt",
    "multiprocessing", "netrc", "numbers", "operator", "os", "pathlib",
    "pickle", "pipes", "platform", "plistlib", "pprint", "queue", "quopri",
    "random", "re", "secrets", "select", "selectors", "shlex", "shutil",
    "signal", "smtplib", "socket", "socketserver", "sqlite3", "ssl", "stat",
    "statistics", "string", "struct", "subprocess", "sys", "sysconfig",
    "tarfile", "tempfile", "textwrap", "threading", "time", "timeit", "token",
    "tokenize", "traceback", "types", "typing", "unicodedata", "unittest",
    "urllib", "uuid", "venv", "warnings", "wave", "weakref", "webbrowser",
    "winreg", "winsound", "wsgiref", "xml", "xmlrpc", "zipfile", "zipimport",
    "zlib",
}


def imported_names(tree):
    """Top-level module names this AST imports, skipping relative imports."""
    out = []
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            out += [a.name.split(".")[0] for a in node.names]
        elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module:
            out.append(node.module.split(".")[0])
    return out


def main():
    stdlib = getattr(sys, "stdlib_module_names", None) or _FALLBACK
    local = {p.stem for p in ROOT.glob("*.py")}   # sibling modules are fine

    bad = []
    for name in FILES:
        path = ROOT / name
        if not path.exists():
            print("missing file: %s" % name)
            return 1
        tree = ast.parse(path.read_text(encoding="utf-8"))
        for mod in imported_names(tree):
            if mod not in stdlib and mod not in local:
                bad.append("%s: %s" % (name, mod))

    if bad:
        print("third-party imports found:")
        for line in bad:
            print("  " + line)
        return 1

    print("OK: stdlib only (python %d.%d)"
          % (sys.version_info.major, sys.version_info.minor))
    return 0


if __name__ == "__main__":
    sys.exit(main())
