#!/usr/bin/env bash
# 在飞牛设备上完成整条构建链：前端 → 内嵌资源 → Go 交叉编译 → fnpack 打包。
#
# 为什么放在设备上跑：源码只有一份，就在这台机器的共享目录里
# （Windows 侧 \\fnos-vm\workspace\opencode_console == 设备 /vol1/1000/workspace/opencode_console）。
# Windows 的 node_modules 里是 win32 的原生二进制，Linux 上跑不了，所以依赖必须在这边装。
#
# 用法（在设备上）：
#     bash tools/build_on_device.sh              # 完整构建
#     bash tools/build_on_device.sh --skip-frontend   # 只重编后端 + 打包
#     bash tools/build_on_device.sh --skip-backend    # 只重新打包
#
# 依赖（都从飞牛应用中心安装，用系统软链 /usr/local/bin/go、/var/apps/nodejs_v24）：
#     Go      go1.24.13 linux/amd64   （应用中心 go-1.24，/usr/local/bin/go 软链）
#     Node    /var/apps/nodejs_v24/target/bin          (node 24.22.3 / npm 11.19.1)
#     fnpack  /usr/local/bin/fnpack                    (1.2.4)
#
# go.mod 里写 `go 1.24`，所以 GOTOOLCHAIN=local 就能直接用商店装的 1.24 编译，不会去
# proxy.golang.org 下载 1.27 工具链（那条路在国内网络下必超时）。
#
# 注意：经 SMB 写入的文件权限会变成 000，脚本开头会统一修一次；不要在 Windows 上
# 直接跑这个脚本。

set -euo pipefail

WORKSPACE=/vol1/1000/workspace
REPO=$WORKSPACE/opencode_console
GO_BIN=${GO_BIN:-go}
export PATH=/usr/local/bin:/var/apps/nodejs_v24/target/bin:$PATH
# 只用系统装的 1.24，不让 go 自己去 proxy.golang.org 下工具链（国内网络必超时）
export GOTOOLCHAIN=local
# Go 的缓存与 module 缓存都放共享盘，别落到 /home/zhouhai（该用户没有家目录）
export GOMODCACHE=$WORKSPACE/.tools/gomodcache
export GOCACHE=$WORKSPACE/.tools/gocache
# fnpack 1.3.3 把开发者证书放在 $HOME/.config/fnpack，设备上 zhouhai 没有家目录，统一指到共享盘
export HOME=${HOME:-$WORKSPACE/.tools/home}
mkdir -p "$HOME"
export GOFLAGS=-buildvcs=false
# 模块下载同样走国内代理：设备直连 proxy.golang.org 会卡在 IPv6 超时
export GOPROXY=${GOPROXY:-https://goproxy.cn,direct}
export npm_config_cache=$WORKSPACE/.tools/npm-cache

SKIP_FRONTEND=0
SKIP_BACKEND=0
for arg in "$@"; do
  case $arg in
    --skip-frontend) SKIP_FRONTEND=1 ;;
    --skip-backend) SKIP_BACKEND=1 ;;
    *) echo "未知参数：$arg" >&2; exit 2 ;;
  esac
done

mkdir -p "$GOMODCACHE" "$GOCACHE" "$npm_config_cache"

# SMB 落盘的文件一律 000，先修权限再干活
chmod -R u+rwX "$REPO" 2>/dev/null || true

FE=$REPO/opencode-console-go/frontend
BE=$REPO/opencode-console-go/backend
FPK=$REPO/opencode-console-fpk
EMBED=$BE/embed

version=$(sed -n 's/^version[[:space:]]*=[[:space:]]*//p' "$FPK/manifest" | head -1 | tr -d '[:space:]')
[ -n "$version" ] || { echo "读不到 manifest 的 version" >&2; exit 1; }
echo "== 目标版本 $version"

if [ "$SKIP_FRONTEND" -eq 0 ]; then
  echo "== 前端构建"
  if [ ! -d "$FE/node_modules" ]; then
    echo "-- node_modules 不存在，先 npm ci"
    ( cd "$FE" && npm ci --no-audit --no-fund )
  fi
  ( cd "$FE" && npm run build )

  echo "== 复制前端产物到 backend/embed"
  # go:embed all:embed 会把目录里的一切打进二进制，先清空再拷，避免旧文件残留
  find "$EMBED" -mindepth 1 -maxdepth 1 ! -name .gitkeep -exec rm -rf {} +
  cp -a "$FE/dist/." "$EMBED/"
else
  echo "== 跳过前端构建"
fi

if [ "$SKIP_BACKEND" -eq 0 ]; then
  echo "== Go 编译（linux/amd64）"
  mkdir -p "$FPK/app/bin"
  ( cd "$BE" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
      "$GO_BIN" build -trimpath \
        -ldflags "-s -w -X main.consoleVersion=$version" \
        -o "$FPK/app/bin/opencode-console" . )
  echo "-- $(stat -c%s "$FPK/app/bin/opencode-console") 字节"
else
  echo "== 跳过后端编译"
fi

# 版本一致性校验：包里的二进制必须就是 manifest 的版本。共享目录里 app/bin 是构建
# 产物，可能被 Windows 侧的旧文件覆盖；--skip-backend 时尤其危险（1.3.2 的包里装过
# 1.2.1 的二进制，就是 rsync 把本地旧产物同步上来后直接打包导致的）。
BIN="$FPK/app/bin/opencode-console"
if [ ! -x "$BIN" ]; then
  echo "!! 缺少 $BIN（去掉 --skip-backend 重新编译）" >&2
  exit 1
fi
binver=$("$BIN" --version 2>/dev/null | head -1 | tr -d '[:space:]')
if [ "$binver" != "$version" ]; then
  echo "!! 包内二进制版本 '$binver' 与 manifest '$version' 不一致" >&2
  echo "   app/bin/opencode-console 可能是旧产物；去掉 --skip-backend 重编，或先删掉该文件。" >&2
  exit 1
fi
echo "-- 二进制版本 $binver"

echo "== 同步 appname 派生配置"
python3 "$REPO/tools/sync_ui_config.py" --root "$FPK"

echo "== fnpack 打包"
chmod +x "$FPK/app/bin/"* "$FPK/cmd/"* "$FPK/build.sh"
rm -rf "$FPK/.tools"   # 旧版 Linux fnpack 二进制，传上来会导致 .tools/fnpack 权限错误
APPNAME=$(sed -n 's/^appname[[:space:]]*=[[:space:]]*//p' "$FPK/manifest" | head -1)
[ -n "$APPNAME" ] || APPNAME=opencodeconsole
( cd "$FPK" && rm -f "$APPNAME.fpk" && fnpack build )

# 产物名只带 manifest 版本（a.b.c），不再追加 -1/-2 归档序号：同一版本重新打包
# 直接覆盖旧文件。版本号本身就是唯一标识，文件名不参与升级判断。
OUT=${OUT:-$WORKSPACE/opencodeconsole_x86_${version}.fpk}
[ -e "$OUT" ] && echo "-- 覆盖同版本旧包：$OUT"
cp -f "$FPK/$APPNAME.fpk" "$OUT"
chmod u+rw "$OUT"
echo "== 完成：$OUT"
ls -l "$OUT"
sha256sum "$OUT"
