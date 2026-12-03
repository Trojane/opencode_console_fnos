#!/usr/bin/env python3
"""按 manifest 的 appname 生成构建期配置，保证 appname 只有一个来源。

飞牛统一网关规则（公开路径避免点号）：
- gatewayPrefix = /app/<appname 点换横杠>
- gatewaySocket = <appname>.sock（socket 是文件名，保留点号）
- 入口 ID / desktop_applaunchname = <appname>.gateway / <appname>.open

用法：
    python tools/sync_ui_config.py                # 生成
    python tools/sync_ui_config.py --check        # 只检查是否已同步
    python tools/sync_ui_config.py --root <fpk>   # 指定 opencode-console-fpk 目录
"""

import argparse
import json
import re
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
DEFAULT_ROOT = HERE.parent / "opencode-console-fpk"


def fail(msg):
    print(f"sync_ui_config: {msg}", file=sys.stderr)
    sys.exit(1)


def read_text(path):
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def write_text(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="\n") as f:
        f.write(text)


def manifest_appname(text):
    m = re.search(r"^appname\s*=\s*([^\s#]+)\s*$", text, re.M)
    if not m:
        fail("manifest 缺少 appname=")
    return m.group(1)


def slug(appname):
    return appname.replace(".", "-")


def render(template, values):
    def repl(m):
        key = m.group(1)
        if key not in values:
            fail(f"模板里有未知占位符 {{{{{key}}}}}")
        return values[key]

    return re.sub(r"\{\{([A-Z_]+)\}\}", repl, template)


def sync(root, check=False):
    root = Path(root).resolve()
    manifest_path = root / "manifest"
    if not manifest_path.is_file():
        fail(f"找不到 {manifest_path}")
    manifest_text = read_text(manifest_path)
    appname = manifest_appname(manifest_text)
    prefix = "/app/" + slug(appname)
    socket = appname + ".sock"

    template_path = root / "ui-config.tmpl"
    if not template_path.is_file():
        fail(f"找不到 {template_path}")
    config_text = render(
        read_text(template_path),
        {"APPNAME": appname, "GATEWAY_PREFIX": prefix, "SOCKET": socket},
    )

    config_path = root / "app" / "ui" / "config"
    current = read_text(config_path) if config_path.is_file() else None
    if check:
        if current != config_text:
            fail(f"{config_path} 与 manifest/template 不同步；运行 python tools/sync_ui_config.py")
    else:
        write_text(config_path, config_text)

    # config/resource：共享目录名跟随 appname（@appshare/<appname>）。
    resource_path = root / "config" / "resource"
    resource_changed = False
    if resource_path.is_file():
        try:
            resource = json.loads(read_text(resource_path))
        except Exception as e:
            fail(f"{resource_path} 不是合法 JSON: {e}")
        shares = (resource.get("data-share") or {}).get("shares") or []
        if not shares:
            fail(f"{resource_path} 缺少 data-share.shares")
        if shares[0].get("name") != appname:
            shares[0]["name"] = appname
            resource_changed = True
        if check:
            if resource_changed:
                fail(f"{resource_path} 的共享目录名未跟随 appname={appname}")
        else:
            write_text(resource_path, json.dumps(resource, ensure_ascii=False, indent=2) + "\n")

    # desktop_applaunchname 必须指向生成的 .gateway 入口。
    want = f"{appname}.gateway"
    new_manifest, n = re.subn(
        r"^desktop_applaunchname\s*=.*$",
        f"desktop_applaunchname={want}",
        manifest_text,
        count=1,
        flags=re.M,
    )
    if n == 0:
        fail("manifest 缺少 desktop_applaunchname=")
    if check:
        if new_manifest != manifest_text:
            fail(f"manifest 的 desktop_applaunchname 应为 {want}")
    elif new_manifest != manifest_text:
        write_text(manifest_path, new_manifest)

    print(f"appname={appname} prefix={prefix} socket={socket} desktop_applaunchname={want}")
    if not check:
        print(f"updated {config_path}")
        if resource_changed:
            print(f"updated {resource_path}")
    return new_manifest


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--root", default=str(DEFAULT_ROOT), help="opencode-console-fpk 目录")
    ap.add_argument("--check", action="store_true", help="只检查，不写文件")
    args = ap.parse_args()
    sync(args.root, check=args.check)


if __name__ == "__main__":
    main()
