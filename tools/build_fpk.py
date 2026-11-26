#!/usr/bin/env python3
"""把 opencode-console-fpk/ 打包成可安装的 FPK。

用法：
    python tools/build_fpk.py
    FPK_OUT_DIR=/tmp python tools/build_fpk.py   # 自定义输出目录

输出：<仓库上一级>/opencodeconsole_x86_<manifest 版本>.fpk

规则（对应 docs/开发踩坑记录.md）：
- 外壳的 cmd/config/wizard/manifest/图标**一律取自源码目录**，绝不复用旧包（第 1 条）；
- tar 内路径统一正斜杠，bin/、*.sh、cmd/* 设 0755（第 10 条）；
- 打包后自检：版本号、启动端口、wizard/install 是否已移除。
"""

import io
import json
import os
import re
import sys
import tarfile

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, ".."))
ROOT = os.path.join(REPO, "opencode-console-fpk")
OUT_DIR = os.environ.get("FPK_OUT_DIR") or os.path.abspath(os.path.join(REPO, ".."))

manifest_text = open(os.path.join(ROOT, "manifest"), encoding="utf-8").read()
m = re.search(r"^version=(.+)$", manifest_text, re.M)
version = (m.group(1).strip() if m else "0.0.0")
OUT = os.path.join(OUT_DIR, f"opencodeconsole_x86_{version}.fpk")

BIN = os.path.join(ROOT, "app", "bin", "opencode-console")
if not os.path.isfile(BIN):
    sys.exit(
        f"缺少后端二进制：{BIN}\n"
        "先编译：cd opencode-console-go/backend && "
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

# 1) app.tgz：内容 = app/ 下全部，条目名不带 app/ 前缀
app_dir = os.path.join(ROOT, "app")
buf = io.BytesIO()
with tarfile.open(fileobj=buf, mode="w:gz") as tf:
    entries = []
    for root, dirs, files in os.walk(app_dir):
        dirs.sort()
        files.sort()
        rel = os.path.relpath(root, app_dir).replace("\\", "/")
        if rel != ".":
            entries.append((rel, True))
        for f in files:
            entries.append(((rel + "/" + f) if rel != "." else f, False))
    entries.sort(key=lambda x: x[0])
    for name, is_dir in entries:
        full = os.path.join(app_dir, name.replace("/", os.sep))
        ti = tf.gettarinfo(full, arcname=name)
        ti.uid = ti.gid = 0
        ti.uname = ti.gname = "root"
        if is_dir:
            ti.mode = 0o755
            tf.addfile(ti)
        else:
            ti.mode = 0o755 if (name.startswith("bin/") or name.endswith(".sh")) else 0o644
            with open(full, "rb") as fh:
                data = to_lf(name, fh.read())
            ti.size = len(data)
            tf.addfile(ti, io.BytesIO(data))
app_tgz = buf.getvalue()
print("app.tgz bytes:", len(app_tgz))

# 2) 外壳：源码目录里的 manifest / 图标 / cmd / config / wizard
TOP_FILES = ["manifest", "ICON.PNG", "ICON_256.PNG", "health.json"]
TOP_DIRS = ["cmd", "config", "wizard"]

outbuf = io.BytesIO()
with tarfile.open(fileobj=outbuf, mode="w:gz") as tf:
    ti = tarfile.TarInfo("app.tgz")
    ti.size = len(app_tgz)
    ti.mode = 0o644
    ti.uid = ti.gid = 0
    ti.uname = ti.gname = "root"
    ti.mtime = 1795619359
    tf.addfile(ti, io.BytesIO(app_tgz))

    def add_file(name, full, mode):
        data = to_lf(name, open(full, "rb").read())
        ti = tarfile.TarInfo(name)
        ti.size = len(data)
        ti.mode = mode
        ti.uid = ti.gid = 0
        ti.uname = ti.gname = "root"
        ti.mtime = 1795619359
        tf.addfile(ti, io.BytesIO(data))

    for name in TOP_FILES:
        full = os.path.join(ROOT, name)
        if os.path.isfile(full):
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
                ti = tarfile.TarInfo(name)
                ti.type = tarfile.DIRTYPE
                ti.mode = 0o755
                ti.uid = ti.gid = 0
                ti.uname = ti.gname = "root"
                ti.mtime = 1795619359
                tf.addfile(ti)
            else:
                add_file(
                    name,
                    full,
                    0o755 if (full.endswith(".sh") or "/cmd/" in full.replace("\\", "/")) else 0o644,
                )

data = outbuf.getvalue()
open(OUT, "wb").write(data)
print("written:", OUT, len(data), "bytes")

# 3) 自检：把刚写出的包重新打开，确认关键项正确
with tarfile.open(OUT, "r:gz") as tf:
    names = tf.getnames()
    packed_manifest = tf.extractfile("manifest").read().decode("utf-8")
    packed_ver = re.search(r"^version=(.+)$", packed_manifest, re.M).group(1).strip()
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
    # CR 检查：Linux 端执行带 \r 的脚本会 bad interpreter，必须挡住。
    cr_files = []
    for m in tf.getmembers():
        if m.isfile() and as_text(m.name):
            if b"\r" in tf.extractfile(m).read():
                cr_files.append(m.name)

if packed_ver != version:
    sys.exit(f"自检失败：包内版本 {packed_ver} != manifest {version}")
if not port_ok:
    sys.exit("自检失败：cmd/main 里没有 TARGET_PORT:-14567（是不是又复用了旧包？）")
# 这两项是「原生目录选择器 + TRIM_API_TOKEN」的前置条件，缺了目录页会报
# TRIM_API_TOKEN not set、pickUserFile 抛 NotSupportedInExtensionHost。2.3.4 由自检兜住。
if "micro_app=true" not in packed_manifest:
    sys.exit("自检失败：manifest 缺少 micro_app=true（JS SDK / TRIM_API_TOKEN 依赖）")
if '"api-scope"' not in resource_raw:
    sys.exit("自检失败：config/resource 缺少 api-scope（原生目录授权依赖）")
if "wizard/install" in names:
    # 2.2.7 起安装向导只允许有 workspace 一项；旧的端口/密码/镜像源/代理不许回来。
    raw = install_raw
    try:
        steps = json.loads(raw)
    except Exception as e:
        sys.exit(f"自检失败：wizard/install 不是合法 JSON：{e}")
    fields = [
        it.get("field")
        for st in steps
        for it in st.get("items", [])
        if it.get("field")
    ]
    # 2.2.8 起安装向导只放说明，不收集任何字段：工作目录改由首次启动的
    # WorkspaceSetupGate 调飞牛目录选择器完成（向导没有目录选择器）。
    if fields:
        sys.exit(f"自检失败：wizard/install 不应收集字段（当前 {fields}）")
if "wizard/config" in names:
    sys.exit("自检失败：wizard/config 还在包里，应用设置里会多出「运行设置」页")
if "wizard/uninstall" not in names:
    sys.exit("自检失败：缺少 wizard/uninstall，卸载时将没有保留/删除选项")

if cr_files:
    sys.exit(f"自检失败：以下文本文件仍含 CR：{cr_files}")

print(f"自检通过：version={version}，端口 14567，安装向导只放说明页，无运行设置向导，有卸载向导，文本全为 LF")
