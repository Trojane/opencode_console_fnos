#!/usr/bin/env python3
"""把 opencode-console-fpk/ 打包成可安装的 FPK。

用法：
    python tools/build_fpk.py                    # x86（读取 manifest 的 platform）
    python tools/build_fpk.py --platform arm     # 打 ARM 包（自行构建用，需先编 arm64 二进制；不对外发布）
    python tools/build_fpk.py --out-dir dist     # 自定义输出目录

输出：<仓库上一级>/opencodeconsole_<platform>_<manifest 版本>.fpk

规则（对应 docs/开发踩坑记录.md）：
- 外壳的 cmd/config/wizard/manifest/图标**一律取自源码目录**，绝不复用旧包（第 1 条）；
- tar 内路径统一正斜杠，bin/、*.sh、cmd/* 设 0755（第 10 条）；
- 所有条目使用固定 mtime、gzip 头 mtime=0，同一个源码树重复打包得到相同字节；
- 打包后自检：版本号 / 平台 / 启动端口 / 必需文件 / 图标 / wizard 规则 / 文本无 CR。
"""

import argparse
import gzip
import io
import json
import os
import re
import struct
import sys
import tarfile

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, ".."))
ROOT = os.path.join(REPO, "opencode-console-fpk")

# 打包前按 manifest 的 appname 生成 app/ui/config、共享目录名与入口名，
# 保证 appname 只在 manifest 定义一次。
sys.path.insert(0, HERE)
import sync_ui_config

# 固定 mtime（2026-11-26T00:00:00Z 附近）让重复构建产生相同字节。
FIXED_MTIME = 1795619359
PLATFORMS = ("x86", "arm")

parser = argparse.ArgumentParser(description="打包 opencodeconsole FPK")
parser.add_argument("--platform", choices=PLATFORMS, help="目标架构（默认读 manifest）")
parser.add_argument("--out-dir", default=os.environ.get("FPK_OUT_DIR") or os.path.abspath(os.path.join(REPO, "..")))
args = parser.parse_args()

manifest_text = sync_ui_config.sync(ROOT)
version = (re.search(r"^version=(.+)$", manifest_text, re.M) or [None, "0.0.0"])[1].strip()
declared_platform = (re.search(r"^platform=(.+)$", manifest_text, re.M) or [None, "x86"])[1].strip()
platform = args.platform or declared_platform
if platform not in PLATFORMS:
    sys.exit(f"manifest 里的 platform={platform} 无效（只支持 {'/'.join(PLATFORMS)}）")

OUT_DIR = os.path.abspath(args.out_dir)
os.makedirs(OUT_DIR, exist_ok=True)
OUT = os.path.join(OUT_DIR, f"opencodeconsole_{platform}_{version}.fpk")

BIN = os.path.join(ROOT, "app", "bin", "opencode-console")
if not os.path.isfile(BIN):
    sys.exit(
        f"缺少后端二进制：{BIN}\n"
        "先编译（或用一键脚本）：python tools/build.py\n"
        "手动：cd opencode-console-go/backend && "
        "CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' "
        "-o ../../opencode-console-fpk/app/bin/opencode-console ."
    )

# 文本文件统一转 LF 再进包。Windows 上编辑出来的 CRLF 会让 Linux 端的
# `#!/bin/bash\r` 报 bad interpreter，或者让变量值末尾带 \r（路径全部错）。
TEXT_NAMES = {"manifest", "health.json", "bin/opencode"}
TEXT_PREFIX = ("cmd/", "wizard/", "config/")
TEXT_EXT = {
    ".sh", ".bash", ".js", ".mjs", ".cjs", ".ts", ".json", ".css", ".html", ".htm",
    ".svg", ".md", ".txt", ".yml", ".yaml", ".conf", ".ini",
}


def as_text(name: str) -> bool:
    if name in TEXT_NAMES or name.startswith(TEXT_PREFIX):
        return True
    return os.path.splitext(name)[1].lower() in TEXT_EXT


def to_lf(name: str, data: bytes) -> bytes:
    if as_text(name) and b"\r\n" in data:
        return data.replace(b"\r\n", b"\n")
    return data


def open_tgz(buf: io.BytesIO) -> tuple[tarfile.TarFile, gzip.GzipFile]:
    """可复现的 .tgz：gzip 头 mtime=0，条目 mtime 由调用方固定。"""
    gz = gzip.GzipFile(fileobj=buf, mode="wb", compresslevel=9, mtime=0)
    tf = tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT)
    return tf, gz


def tarinfo(name: str, size: int, mode: int, is_dir: bool = False) -> tarfile.TarInfo:
    ti = tarfile.TarInfo(name)
    ti.size = size
    ti.mode = mode
    ti.uid = ti.gid = 0
    ti.uname = ti.gname = "root"
    ti.mtime = FIXED_MTIME
    if is_dir:
        ti.type = tarfile.DIRTYPE
    return ti


# 1) app.tgz：内容 = app/ 下全部，条目名不带 app/ 前缀
app_dir = os.path.join(ROOT, "app")
buf = io.BytesIO()
with_entries = []
for root, dirs, files in os.walk(app_dir):
    dirs.sort()
    files.sort()
    rel = os.path.relpath(root, app_dir).replace("\\", "/")
    if rel != ".":
        with_entries.append((rel, True))
    for f in files:
        with_entries.append(((rel + "/" + f) if rel != "." else f, False))
with_entries.sort(key=lambda x: x[0])

tf, gz = open_tgz(buf)
for name, is_dir in with_entries:
    full = os.path.join(app_dir, name.replace("/", os.sep))
    if is_dir:
        tf.addfile(tarinfo(name, 0, 0o755, True))
    else:
        data = to_lf(name, open(full, "rb").read())
        mode = 0o755 if (name.startswith("bin/") or name.endswith(".sh")) else 0o644
        tf.addfile(tarinfo(name, len(data), mode), io.BytesIO(data))
tf.close()
gz.close()
app_tgz = buf.getvalue()
print("app.tgz bytes:", len(app_tgz))

# 2) 外壳：源码目录里的 manifest / 图标 / cmd / config / wizard
TOP_FILES = ["manifest", "ICON.PNG", "ICON_256.PNG", "health.json"]
TOP_DIRS = ["cmd", "config", "wizard"]

# 把 platform 覆盖成本次要打的架构（源码 manifest 只声明默认架构）。
packed_manifest = re.sub(r"^platform=.*$", f"platform={platform}", manifest_text, count=1, flags=re.M)

outbuf = io.BytesIO()
tf, gz = open_tgz(outbuf)
tf.addfile(tarinfo("app.tgz", len(app_tgz), 0o644), io.BytesIO(app_tgz))


def add_bytes(name: str, data: bytes, mode: int) -> None:
    tf.addfile(tarinfo(name, len(data), mode), io.BytesIO(data))


def add_file(name: str, full: str, mode: int) -> None:
    add_bytes(name, to_lf(name, open(full, "rb").read()), mode)


for name in TOP_FILES:
    full = os.path.join(ROOT, name)
    if not os.path.isfile(full):
        continue
    if name == "manifest":
        add_bytes(name, packed_manifest.encode("utf-8"), 0o644)
    else:
        add_file(name, full, 0o644)

for d in TOP_DIRS:
    full_dir = os.path.join(ROOT, d)
    if not os.path.isdir(full_dir):
        continue
    entries = []
    for root, dirs, files in os.walk(full_dir):
        dirs.sort()
        files.sort()
        rel = os.path.relpath(root, ROOT).replace("\\", "/")
        entries.append((rel, True))
        for f in files:
            entries.append(((rel + "/" + f), False))
    entries.sort(key=lambda x: x[0])
    for name, is_dir in entries:
        full = os.path.join(ROOT, name.replace("/", os.sep))
        if is_dir:
            tf.addfile(tarinfo(name, 0, 0o755, True))
        else:
            mode = 0o755 if (full.endswith(".sh") or "/cmd/" in full.replace("\\", "/")) else 0o644
            add_file(name, full, mode)

tf.close()
gz.close()

data = outbuf.getvalue()
open(OUT, "wb").write(data)
print("written:", OUT, len(data), "bytes")

# 3) 自检：把刚写出的包重新打开，确认关键项正确
with tarfile.open(OUT, "r:gz") as tf:
    names = tf.getnames()
    packed = tf.extractfile("manifest").read().decode("utf-8")
    packed_ver = re.search(r"^version=(.+)$", packed, re.M).group(1).strip()
    packed_platform = (re.search(r"^platform=(.+)$", packed, re.M) or [None, ""])[1].strip()
    main_sh = tf.extractfile("cmd/main").read().decode("utf-8")
    port_ok = "TARGET_PORT:-14567" in main_sh
    install_raw = (
        tf.extractfile("wizard/install").read().decode("utf-8")
        if "wizard/install" in names
        else ""
    )
    resource_raw = (
        tf.extractfile("config/resource").read().decode("utf-8")
        if "config/resource" in names
        else ""
    )
    icon_headers = {}
    for icon in ("ICON.PNG", "ICON_256.PNG"):
        if icon in names:
            raw = tf.extractfile(icon).read(33)
            icon_headers[icon] = struct.unpack(">II", raw[16:24])
    # CR 检查：Linux 端执行带 \r 的脚本会 bad interpreter，必须挡住。
    cr_files = []
    for m in tf.getmembers():
        if m.isfile() and as_text(m.name):
            if b"\r" in tf.extractfile(m).read():
                cr_files.append(m.name)

if packed_ver != version:
    sys.exit(f"自检失败：包内版本 {packed_ver} != manifest {version}")
if packed_platform != platform:
    sys.exit(f"自检失败：包内 platform={packed_platform} != {platform}")
for field in ("appname", "display_name", "desc", "source", "maintainer", "os_min_version"):
    if not re.search(rf"^{field}=.+$", packed, re.M):
        sys.exit(f"自检失败：manifest 缺少必要字段 {field}=")
if not port_ok:
    sys.exit("自检失败：cmd/main 里没有 TARGET_PORT:-14567（是不是又复用了旧包？）")
# 这两项是「原生目录选择器 + TRIM_API_TOKEN」的前置条件，缺了目录页会报
# TRIM_API_TOKEN not set、pickUserFile 抛 NotSupportedInExtensionHost，由自检兜住。
if "micro_app=true" not in packed:
    sys.exit("自检失败：manifest 缺少 micro_app=true（JS SDK / TRIM_API_TOKEN 依赖）")
if '"api-scope"' not in resource_raw:
    sys.exit("自检失败：config/resource 缺少 api-scope（原生目录授权依赖）")
if icon_headers.get("ICON.PNG") != (64, 64):
    sys.exit(f"自检失败：ICON.PNG 不是 64×64（实际 {icon_headers.get('ICON.PNG')}）")
if icon_headers.get("ICON_256.PNG") != (256, 256):
    sys.exit(f"自检失败：ICON_256.PNG 不是 256×256（实际 {icon_headers.get('ICON_256.PNG')}）")
if "wizard/install" in names:
    # 安装向导文件已移除（应用中心不接受零步骤向导）。
    # 若以后加回来，只允许放说明，不允许收集字段。
    try:
        steps = json.loads(install_raw)
    except Exception as e:
        sys.exit(f"自检失败：wizard/install 不是合法 JSON：{e}")
    fields = [it.get("field") for st in steps for it in st.get("items", []) if it.get("field")]
    if fields:
        sys.exit(f"自检失败：wizard/install 不应收集字段（当前 {fields}）")
if "wizard/config" in names:
    sys.exit("自检失败：wizard/config 还在包里，应用设置里会多出「运行设置」页")
if "wizard/uninstall" not in names:
    sys.exit("自检失败：缺少 wizard/uninstall，卸载时将没有保留/删除选项")

if cr_files:
    sys.exit(f"自检失败：以下文本文件仍含 CR：{cr_files}")

print(
    f"自检通过：version={version}，platform={platform}，端口 14567，"
    "必需字段/图标/wizard 规则正常，文本全为 LF"
)
