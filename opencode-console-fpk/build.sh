#!/bin/bash
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
GO_SRC="${ROOT}/../opencode-console-go"
cd "$ROOT"

# ===== 版本号自动递增（每次构建 patch +1）=====
CUR_VERSION=$(sed -n 's/^version=//p' manifest | head -1 | tr -d '\r')
if [ -z "$CUR_VERSION" ]; then CUR_VERSION="1.0.0"; fi
MAJOR=$(echo "$CUR_VERSION" | cut -d. -f1)
MINOR=$(echo "$CUR_VERSION" | cut -d. -f2)
PATCH=$(echo "$CUR_VERSION" | cut -d. -f3)
[ -z "$PATCH" ] && PATCH=0
NEW_VERSION="${MAJOR}.${MINOR}.$((PATCH + 1))"

sed -i "s/^version=.*/version=${NEW_VERSION}/" manifest
sed -i "s/^changelog=.*/changelog=修复安装：仅装当前平台二进制(1.1GB→270MB)、代理注入npm、放宽超时并落盘安装日志；增强插件改为随包内置(消除npm 404)；插件命令适配opencode(移除--profile)/" manifest
sed -i \
  -e "s/v${CUR_VERSION}/v${NEW_VERSION}/g" \
  -e "s/opencodeconsole_${CUR_VERSION}\.fpk/opencodeconsole_${NEW_VERSION}.fpk/g" \
  -e "s/opencodeconsole_x86_${CUR_VERSION}\.fpk/opencodeconsole_x86_${NEW_VERSION}.fpk/g" \
  -e "s/opencodeconsole_arm_${CUR_VERSION}\.fpk/opencodeconsole_arm_${NEW_VERSION}.fpk/g" \
  README.md
echo "版本号递增：${CUR_VERSION} → ${NEW_VERSION}"

# ===== 编译 Go 后端（前端已 embed 在 opencode-console-go/backend/embed）=====
if command -v /usr/local/go1.27/bin/go >/dev/null 2>&1; then
  GO_BIN=/usr/local/go1.27/bin/go
elif command -v go >/dev/null 2>&1; then
  GO_BIN=$(command -v go)
else
  echo "未找到 Go 工具链（需要 go 1.27+，沙箱路径 /usr/local/go1.27/bin/go）" >&2
  exit 1
fi

export GOROOT="$(dirname "$GO_BIN" | xargs dirname)"
export PATH="$(dirname "$GO_BIN"):$PATH"
echo "使用工具链: $($GO_BIN version), GOROOT=$GOROOT"
export GOCACHE="${GOCACHE:-/tmp/gocache_build}"
export GOPATH="${GOPATH:-/tmp/gopath_build}"
export GOFLAGS=-buildvcs=false

mkdir -p "$ROOT/app/bin"
# ===== 内置插件（增强插件随包发布，不在 npm 上）=====
# 控制台的「增强插件」是 opencode-fnos-advanced（飞牛目录桥），它从未发布到 npm：
# 运行时去 registry 查版本只会得到 404。这里把插件源码/产物随 FPK 一起带上，
# 控制台读取 <APPDIR>/builtin-plugins/<包名>/package.json 里的版本号。
BUILTIN_DIR="$ROOT/app/builtin-plugins"
rm -rf "$BUILTIN_DIR"
mkdir -p "$BUILTIN_DIR"
if [ -d "$ROOT/plugin/opencode-fnos-advanced" ]; then
  cp -R "$ROOT/plugin/opencode-fnos-advanced" "$BUILTIN_DIR/opencode-fnos-advanced"
  echo "内置插件：opencode-fnos-advanced $(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$BUILTIN_DIR/opencode-fnos-advanced/package.json" | head -1)"
else
  echo "警告：未找到 plugin/opencode-fnos-advanced，增强插件版本将显示不可用" >&2
fi
# 当前主机架构二进制（fnpack platform=all 主包用）
HOST_ARCH=$(uname -m)
case "$HOST_ARCH" in
  x86_64) GOARCH_HOST=amd64 ;;
  aarch64|arm64) GOARCH_HOST=arm64 ;;
  *) GOARCH_HOST=amd64 ;;
esac
echo "编译 Go 后端（${GOARCH_HOST}）..."
( cd "$GO_SRC/backend" && CGO_ENABLED=0 GOARCH=$GOARCH_HOST go build -trimpath -ldflags='-s -w' \
  -o "$ROOT/app/bin/opencode-console" . )
chmod +x "$ROOT/app/bin/opencode-console"

# ===== fnpack 打包 =====
TOOLS_DIR="${ROOT}/.tools"
mkdir -p "$TOOLS_DIR"
FNPACK_BIN="${FNPACK_BIN:-}"
if [ -z "$FNPACK_BIN" ] && command -v fnpack >/dev/null 2>&1; then
  FNPACK_BIN=$(command -v fnpack)
fi
if [ -z "$FNPACK_BIN" ] && [ -x "${TOOLS_DIR}/fnpack" ]; then
  FNPACK_BIN="${TOOLS_DIR}/fnpack"
fi
if [ -z "$FNPACK_BIN" ]; then
  case "$(uname -s):$(uname -m)" in
    Linux:x86_64)      URL="https://static2.fnnas.com/fnpack/fnpack-1.3.3-linux-amd64" ;;
    Linux:aarch64|Linux:arm64) URL="https://static2.fnnas.com/fnpack/fnpack-1.3.3-linux-arm" ;;
    Darwin:x86_64)     URL="https://static2.fnnas.com/fnpack/fnpack-1.3.3-darwin-amd64" ;;
    Darwin:arm64)      URL="https://static2.fnnas.com/fnpack/fnpack-1.3.3-darwin-arm64" ;;
    *) echo "未找到 fnpack，且当前平台无法自动下载。请设置 FNPACK_BIN。" >&2; exit 1 ;;
  esac
  echo "下载官方 fnpack..."
  curl -fsSL -o "${TOOLS_DIR}/fnpack" "$URL"
  chmod +x "${TOOLS_DIR}/fnpack"
  FNPACK_BIN="${TOOLS_DIR}/fnpack"
fi

chmod +x cmd/* app/bin/opencode-console

# 每次构建前清理所有历史产物（含旧版本号），只保留本次生成的最新包
rm -f "${ROOT}"/*.fpk

cd "$ROOT/.."
if [ "${FNPACK_SIGN:-0}" = "1" ]; then
  "$FNPACK_BIN" build --directory "$ROOT"
else
  echo "未使用开发者证书，生成 --nosign 本地调试包。"
  "$FNPACK_BIN" build --directory "$ROOT" --nosign
fi

cp -f "${ROOT}/../opencodeconsole.fpk" "${ROOT}/opencodeconsole.fpk"
cp -f "${ROOT}/../opencodeconsole.fpk" "${ROOT}/opencodeconsole_${NEW_VERSION}.fpk"
rm -f "${ROOT}/../opencodeconsole.fpk"

# x86 / arm 分包：替换 Go 二进制为对应架构后重新打包
for ARCH in amd64 arm64; do
  TAG=$([ "$ARCH" = "amd64" ] && echo x86 || echo arm)
  BUILD_DIR="${ROOT}/.build-${TAG}"
  rm -rf "$BUILD_DIR"
  mkdir -p "$BUILD_DIR"
  (cd "$ROOT" && tar --exclude='.build-x86' --exclude='.build-arm' --exclude='*.fpk' -cf - .) | (cd "$BUILD_DIR" && tar -xf -)
  echo "编译 ${ARCH} Go 后端..."
  ( cd "$GO_SRC/backend" && CGO_ENABLED=0 GOARCH=$ARCH go build -trimpath -ldflags='-s -w' \
    -o "$BUILD_DIR/app/bin/opencode-console" . )
  sed -i "s/^platform=.*/platform=${TAG}/" "$BUILD_DIR/manifest"
  sed -i 's/^os_min_version=.*/os_min_version=1.0.0/' "$BUILD_DIR/manifest"
  cd "$ROOT/.."
  if [ "${FNPACK_SIGN:-0}" = "1" ]; then
    "$FNPACK_BIN" build --directory "$BUILD_DIR" >/dev/null
  else
    "$FNPACK_BIN" build --directory "$BUILD_DIR" --nosign >/dev/null
  fi
  cp -f "${ROOT}/../opencodeconsole.fpk" "${ROOT}/opencodeconsole_${TAG}_${NEW_VERSION}.fpk"
  rm -f "${ROOT}/../opencodeconsole.fpk"
  rm -rf "$BUILD_DIR"
done

echo "打包完成："
ls -lh "${ROOT}"/opencodeconsole*.fpk
