#!/usr/bin/env bash
# 在本机（192.168.6.200）上远程操作飞牛测试机 192.168.6.219。
#
# 为什么用远程：源码与构建产物统一放在 219 的共享目录
# （/vol1/1000/workspace/opencode_console），本机只做编辑与同步。
#
# 用法（本机运行）：
#     tools/remote_219.sh sync                 # 把仓库同步到 219（不含 node_modules / .git 以外的大文件）
#     tools/remote_219.sh build [参数]         # 在 219 上跑 tools/build_on_device.sh
#     tools/remote_219.sh test                 # 在 219 上跑 go vet / go test / npm run check
#     tools/remote_219.sh ssh '命令'            # 在 219 上执行任意命令
#
# 连接参数可用环境变量覆盖：
#     FN_HOST（默认 192.168.6.219）、FN_PORT（默认 321）、FN_USER（默认 zhouhai）
#     FN_PW   必填，219 上 zhouhai 的 SSH 密码
#
# 注意：219 的 zhouhai 没有家目录（/home/zhouhai 不存在），ssh 每条命令前都会提示
# `Could not chdir to home directory`，不影响执行。go / node / fnpack 都用应用中心装的版本。

set -euo pipefail

HOST=${FN_HOST:-192.168.6.219}
PORT=${FN_PORT:-321}
USER=${FN_USER:-zhouhai}
REMOTE=/vol1/1000/workspace/opencode_console
LOCAL=$(cd "$(dirname "$0")/.." && pwd)

[ -n "${FN_PW:-}" ] || { echo "需要设置 FN_PW（219 上 $USER 的 SSH 密码）" >&2; exit 2; }
export SSHPASS=$FN_PW

SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -p "$PORT")

rsh() { sshpass -e ssh "${SSH_OPTS[@]}" "$USER@$HOST" "$@" 2>&1 | grep -v 'Could not chdir to home directory' || true; }

# 219 上 go 默认要下载的工具链与模块都走国内代理，否则 proxy.golang.org 必超时
REMOTE_ENV='export PATH=/usr/local/bin:/var/apps/nodejs_v24/target/bin:$PATH GOTOOLCHAIN=local GOFLAGS=-buildvcs=false \
HOME=/vol1/1000/workspace/.tools/home \
GOMODCACHE=/vol1/1000/workspace/.tools/gomodcache GOCACHE=/vol1/1000/workspace/.tools/gocache \
npm_config_cache=/vol1/1000/workspace/.tools/npm-cache GOPROXY=https://goproxy.cn,direct;'

case ${1:-} in
  sync)
    shift
    # 构建产物不同步：219 上的 app/bin、embed、.tools 由设备自己编译生成。
    # 以前把 Windows 侧留下的旧 app/bin/opencode-console 同步过去，再用
    # --skip-backend 打包，导致 1.3.2 的包里装的是 1.2.1 的二进制。
    # --delete：本地删掉的文件（如被移除的 terminal.go）必须在设备上同步删掉，
    # 否则残留源码会被编译进包。被 --exclude 的构建产物（app/bin、embed、.tools、
    # node_modules、dist、*.fpk）不受 --delete 影响。
    sshpass -e rsync -az --delete --exclude node_modules --exclude dist \
      --include 'opencode-console-go/backend/embed' \
      --include 'opencode-console-go/backend/embed/.gitkeep' \
      --exclude 'opencode-console-go/backend/embed/*' \
      --exclude 'opencode-console-fpk/app/bin/opencode-console' \
      --exclude 'opencode-console-fpk/.tools/' \
      --exclude 'opencode-console-fpk/*.fpk' \
      -e "ssh ${SSH_OPTS[*]}" "$LOCAL/" "$USER@$HOST:$REMOTE/" \
      2>&1 | grep -v 'Could not chdir to home directory' || true
    echo "== 已同步到 $HOST:$REMOTE"
    ;;
  build)
    shift
    rsh "$REMOTE_ENV cd $REMOTE && bash tools/build_on_device.sh $*"
    ;;
  test)
    rsh "$REMOTE_ENV cd $REMOTE/opencode-console-go/backend && go vet ./... && go test ./... &&
         cd $REMOTE/opencode-console-go/frontend && ([ -d node_modules ] || npm ci --no-audit --no-fund) && npm run check"
    ;;
  ssh)
    shift
    rsh "$REMOTE_ENV $*"
    ;;
  *)
    sed -n '2,26p' "$0" | sed 's/^# \{0,1\}//'
    exit 2
    ;;
esac
