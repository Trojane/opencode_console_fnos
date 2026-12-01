#!/usr/bin/env bash
# 兼容旧入口：实际构建逻辑在仓库根的 Makefile / tools/build.py（跨平台纯 Python 打包，
# 无需 fnpack）。
#
#   ./build.sh                  # x86 包
#   ./build.sh --arch arm       # ARM 包
#   ./build.sh --arch all       # x86 + ARM
#
# 参数会原样透传，详见 `python3 tools/build.py --help`。
# 日常请用仓库根的 `make`（唯一入口），这个脚本只为兼容旧文档与习惯保留。
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

if command -v python3 >/dev/null 2>&1; then
  PY=python3
elif command -v python >/dev/null 2>&1; then
  PY=python
else
  echo "需要 Python 3.9+（找不到 python3 / python）" >&2
  exit 1
fi

exec "$PY" "${ROOT}/../tools/build.py" "$@"
