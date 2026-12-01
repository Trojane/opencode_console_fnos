#!/usr/bin/env python3
"""一键构建 opencodeconsole FPK（Windows / Linux / macOS 通用）。

做的事：
  1. 前端：node_modules 不存在时 npm ci，然后 npm run build；
  2. 把 frontend/dist 拷进 backend/embed（go:embed 要求目录非空）；
  3. 后端：GOOS=linux 交叉编译 Go 二进制到 opencode-console-fpk/app/bin/；
  4. 打包：调用 tools/build_fpk.py 生成 FPK，并打印 SHA-256。

用法：
    python tools/build.py                 # x86 包（默认，也是唯一对外发布的架构）
    python tools/build.py --arch arm      # ARM 包（自行构建用，不对外发布；需要 arm64 Go 工具链）
    python tools/build.py --arch all      # x86 + arm 各一个包（自行构建用）
    python tools/build.py --skip-frontend # 复用已有 dist（只改后端时用）
    python tools/build.py --skip-backend  # 只重新打包（二进制已就绪）
    python tools/build.py --out-dir dist  # 输出目录，默认仓库上一级

环境变量：
    GO_BIN      指定 go 可执行文件（默认 PATH 里的 go）
    NPM_BIN     指定 npm（默认 PATH 里的 npm）
"""

import argparse
import hashlib
import os
import shutil
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, ".."))
GO_DIR = os.path.join(REPO, "opencode-console-go", "backend")
FE_DIR = os.path.join(REPO, "opencode-console-go", "frontend")
FPK_DIR = os.path.join(REPO, "opencode-console-fpk")
EMBED_DIR = os.path.join(GO_DIR, "embed")
BIN_PATH = os.path.join(FPK_DIR, "app", "bin", "opencode-console")

ARCHS = {"x86": "amd64", "arm": "arm64"}


def manifest_version():
    """读 manifest 的 version=，用于注入启动日志里的控制台版本号。"""
    for line in open(os.path.join(FPK_DIR, "manifest"), encoding="utf-8"):
        if line.startswith("version="):
            return line.split("=", 1)[1].strip()
    return "dev"


def run(cmd, cwd=None, env=None):
    print("+ " + " ".join(cmd))
    subprocess.run(cmd, cwd=cwd, env=env, check=True)


def find_tool(env_name, names):
    from_env = os.environ.get(env_name)
    if from_env:
        return from_env
    for name in names:
        path = shutil.which(name)
        if path:
            return path
    sys.exit(f"未找到 {names[0]}：请安装或通过 {env_name} 指定路径")


def build_frontend():
    npm = find_tool("NPM_BIN", ["npm.cmd", "npm"])
    if not os.path.isdir(os.path.join(FE_DIR, "node_modules")):
        run([npm, "ci"], cwd=FE_DIR)
    run([npm, "run", "build"], cwd=FE_DIR)

    dist = os.path.join(FE_DIR, "dist")
    if not os.path.isdir(dist):
        sys.exit(f"前端构建没有产出 {dist}")

    # go:embed all:embed 会把目录里的一切打进二进制，先清空再拷，避免旧文件残留。
    os.makedirs(EMBED_DIR, exist_ok=True)
    for name in os.listdir(EMBED_DIR):
        if name == ".gitkeep":
            continue
        full = os.path.join(EMBED_DIR, name)
        if os.path.isdir(full):
            shutil.rmtree(full)
        else:
            os.remove(full)
    for name in os.listdir(dist):
        src = os.path.join(dist, name)
        dst = os.path.join(EMBED_DIR, name)
        if os.path.isdir(src):
            shutil.copytree(src, dst)
        else:
            shutil.copy2(src, dst)
    print(f"已复制前端产物到 {EMBED_DIR}")


def build_backend(arch):
    go = find_tool("GO_BIN", ["go.exe", "go"])
    goarch = ARCHS[arch]
    env = dict(os.environ)
    env.update(
        {
            "CGO_ENABLED": "0",
            "GOOS": "linux",
            "GOARCH": goarch,
            "GOFLAGS": "-buildvcs=false",
        }
    )
    os.makedirs(os.path.dirname(BIN_PATH), exist_ok=True)
    # 版本号注入 main.consoleVersion：启动日志第一行就打出来，排查时不用猜跑的是哪个包。
    version = manifest_version()
    run(
        [
            go,
            "build",
            "-trimpath",
            "-ldflags",
            f"-s -w -X main.consoleVersion={version}",
            "-o",
            BIN_PATH,
            ".",
        ],
        cwd=GO_DIR,
        env=env,
    )
    print(f"已编译 {arch} ({goarch})：{BIN_PATH} ({os.path.getsize(BIN_PATH)} 字节)")


def package(arch, out_dir):
    run(
        [sys.executable, os.path.join(HERE, "build_fpk.py"), "--platform", arch, "--out-dir", out_dir],
        cwd=REPO,
    )


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest().upper()


def main():
    parser = argparse.ArgumentParser(description="构建 opencodeconsole FPK")
    # 只对外发布 x86；arm 编译能力保留，方便自行构建（见 README「构建」一节）。
    parser.add_argument("--arch", choices=["x86", "arm", "all"], default="x86")
    parser.add_argument("--skip-frontend", action="store_true", help="复用已有 frontend/dist")
    parser.add_argument("--skip-backend", action="store_true", help="跳过 Go 编译（二进制已就绪）")
    parser.add_argument("--out-dir", default=os.path.abspath(os.path.join(REPO, "..")))
    args = parser.parse_args()

    if not args.skip_frontend:
        build_frontend()
    else:
        print("跳过前端构建（--skip-frontend）")

    archs = ["x86", "arm"] if args.arch == "all" else [args.arch]
    for arch in archs:
        if not args.skip_backend:
            build_backend(arch)
        else:
            print("跳过后端编译（--skip-backend）")
        package(arch, args.out_dir)

    # build_fpk.py 的产物名里带 manifest 版本号，这里按目录里最新的包算哈希。
    version = None
    for line in open(os.path.join(FPK_DIR, "manifest"), encoding="utf-8"):
        if line.startswith("version="):
            version = line.split("=", 1)[1].strip()
            break
    print("\n构建完成：")
    for arch in archs:
        out = os.path.join(os.path.abspath(args.out_dir), f"opencodeconsole_{arch}_{version}.fpk")
        if os.path.isfile(out):
            print(f"  {out}\n    {os.path.getsize(out)} 字节  SHA-256 {sha256(out)}")


if __name__ == "__main__":
    main()
