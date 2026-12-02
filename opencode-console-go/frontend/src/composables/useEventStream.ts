import { onActivated, onBeforeUnmount, onDeactivated, ref, toValue, watch } from 'vue'
import type { MaybeRefOrGetter, Ref } from 'vue'

// useEventStream 管理一条「会自愈」的 SSE 连接。
//
// 为什么需要它：EventSource 自带重连，但仅限**非致命**断开；一旦显式调用
// close()，浏览器就永久放弃这条连接。此前各视图都在 onerror 里 close()，注释
// 却写着「EventSource 会内置重连」——注释与行为相反。于是反向代理按
// proxy_read_timeout（fnOS 网关 300s）掐断空闲长连接后，前端永远不会重连，
// 后续推送（例如更新包下载进度）就永久收不到，页面卡在旧状态（表现为「实际在
// 下载却一直 0%」）。这里统一改为：断开后按指数退避自动重连，重连成功后后端会
// 立刻下发一份初始快照，状态自然追平。
//
// 用法（url 支持 ref / getter，便于跟随运行期 baseurl 变化）：
//   const { start, stop, connected } = useEventStream(
//     () => sseUrl('/api/update/stream'),
//     { update: (data) => merge(data) }
//   )
//   start()
export interface UseEventStreamOptions {
  /** 重连退避上限（毫秒），默认 15s。 */
  maxDelayMs?: number
  /**
   * 页面进入后台（document.hidden）时断开，回到前台再重连。默认 true。
   *
   * 后端的 opencode 状态流是**每秒**推一次（backend/sse.go 的 handleOpencodeStream，Status() 还要
   * 读 /proc），多标签页/手机切后台时会一直白烧 CPU 与电量。断开是安全的：重连成功后
   * 后端会立刻补发初始快照（各 SSE handler 的首帧都是完整快照），状态自然追平。
   * 终端页的 WebSocket 不走这里，不受影响（会话必须保持挂载）。
   */
  pauseWhenHidden?: boolean
  /**
   * 连接仍处于 open、但超过该毫秒数没有收到任何事件时，主动断开并重连。
   * 默认 0（关闭）。
   *
   * 反向代理/中继可能把上游的 SSE 帧攒住，却一直不关闭连接：浏览器看到的是
   * 「连接正常、但永远没有新消息」，onerror 不会触发，页面就停在旧状态。
   * 对周期性推送（如 opencode 状态流每 2 秒一帧）设置 3 个周期左右的阈值，
   * 可以及时发现这种静默停更并重建连接；重连后后端会补一份完整快照。
   */
  idleTimeoutMs?: number
}

export function useEventStream(
  url: MaybeRefOrGetter<string>,
  handlers: Record<string, (data: unknown, ev: MessageEvent) => void>,
  options: UseEventStreamOptions = {}
) {
  const maxDelayMs = options.maxDelayMs ?? 15000
  const pauseWhenHidden = options.pauseWhenHidden ?? true
  const idleTimeoutMs = options.idleTimeoutMs ?? 0
  /** 当前连接是否存活（已 open 且未断开）。 */
  const connected = ref(false)

  let es: EventSource | null = null
  let retryTimer: ReturnType<typeof setTimeout> | null = null
  let watchdog: ReturnType<typeof setInterval> | null = null
  let lastEventAt = 0
  let opened = false
  let delay = 1000
  let stopped = false
  // 因页面隐藏而主动断开：与 stop() 不同，可见时会自动恢复。
  let paused = false
  // 组件在 <KeepAlive> 里被切走（停用）：这期间 start() 也不能把流打开。
  let deactivated = false

  function clearRetry() {
    if (retryTimer) {
      clearTimeout(retryTimer)
      retryTimer = null
    }
  }

  function clearWatchdog() {
    if (watchdog) {
      clearInterval(watchdog)
      watchdog = null
    }
  }

  // 连接仍是 open、但超过 idleTimeoutMs 没有事件：反代/中继可能把帧攒住了。
  // 主动关掉这条「假活」连接并重连，重连后后端会补一份完整快照。
  function armWatchdog() {
    clearWatchdog()
    if (idleTimeoutMs <= 0) return
    // 连接都还没建立时给更长的宽限：中继握手本身可能就要数秒，
    // 不能把「还在 CONNECTING」误判成「连接假活」。
    const connectGraceMs = Math.max(15000, idleTimeoutMs * 2)
    const tick = Math.max(1000, Math.floor(idleTimeoutMs / 2))
    watchdog = setInterval(() => {
      if (stopped || paused || es === null) return
      const idle = Date.now() - lastEventAt
      if (!opened && idle < connectGraceMs) return
      if (opened && idle < idleTimeoutMs) return
      es.close()
      es = null
      opened = false
      connected.value = false
      clearWatchdog()
      delay = 1000
      scheduleReconnect()
    }, tick)
  }

  function scheduleReconnect() {
    if (stopped || paused || retryTimer) return
    retryTimer = setTimeout(() => {
      retryTimer = null
      open()
    }, delay)
    // 指数退避，避免后端未就绪时高频重试
    delay = Math.min(delay * 2, maxDelayMs)
  }

  function open() {
    if (stopped || paused) return
    es?.close()
    opened = false
    const s = new EventSource(toValue(url))
    es = s
    lastEventAt = Date.now()
    armWatchdog()
    s.onopen = () => {
      // 已被 pause / stop / 新连接替换：这条迟到的 open 不能改当前连接的状态。
      if (es !== s) return
      // 连上即重置退避；后端会在建立连接时立刻推送初始快照。
      delay = 1000
      opened = true
      lastEventAt = Date.now()
      connected.value = true
    }
    for (const [event, handler] of Object.entries(handlers)) {
      s.addEventListener(event, (ev) => {
        lastEventAt = Date.now()
        try {
          handler(JSON.parse((ev as MessageEvent).data), ev as MessageEvent)
        } catch {
          /* 忽略畸形帧，不影响连接 */
        }
      })
    }
    s.onerror = () => {
      // 已被 pause / stop / 新连接替换：旧连接的迟到 error 不再影响当前连接，
      // 否则会在恢复可见后多排一次重连（把刚建好的连接又替换掉）。
      if (es !== s) return
      // 连接断开（网络抖动、反代掐断空闲长连接、后端重启等）：只关掉这条
      // 已失效的连接，然后安排重连；绝不能就此永久放弃。
      connected.value = false
      opened = false
      clearWatchdog()
      s.close()
      es = null
      scheduleReconnect()
    }
  }

  /** 因页面隐藏而断开（可见时自动恢复）。 */
  function pause() {
    if (stopped || paused) return
    paused = true
    clearRetry()
    clearWatchdog()
    es?.close()
    es = null
    opened = false
    connected.value = false
  }

  /** 页面回到前台：重建连接，后端会补一份初始快照。 */
  function resume() {
    if (stopped || !paused) return
    paused = false
    delay = 1000
    open()
  }

  /** 立即重建连接（例如页面回到前台时主动拿一份新快照）。 */
  function restart() {
    if (stopped || paused) return
    delay = 1000
    open()
  }

  function onVisibilityChange() {
    if (!pauseWhenHidden) return
    if (document.hidden) pause()
    else resume()
  }

  /** 建立连接（重复调用会先释放旧连接）。 */
  function start() {
    stopped = false
    clearRetry()
    delay = 1000
    // 在后台启动就先不连：等 visibilitychange 恢复。
    if (pauseWhenHidden && typeof document !== 'undefined' && document.hidden) {
      paused = true
      return
    }
    // 页面已切走（停用中，比如 url 变化触发的重建）：等回到页面再连。
    if (deactivated) {
      paused = true
      return
    }
    paused = false
    open()
  }

  /** 主动停止并释放连接（不再重连）。 */
  function stop() {
    stopped = true
    paused = false
    clearRetry()
    clearWatchdog()
    es?.close()
    es = null
    opened = false
    connected.value = false
  }

  // url 变化（如运行期 baseurl 变更）时重建连接
  watch(
    () => toValue(url),
    () => {
      if (!stopped) start()
    }
  )

  if (pauseWhenHidden && typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', onVisibilityChange)
  }
  onBeforeUnmount(() => {
    if (pauseWhenHidden && typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
    stop()
  })
  // 页面在 <KeepAlive> 里：切走时组件只是停用、不会卸载，流却一直挂着。访问过的
  // 页面越多，同时开着的 SSE 就越多（概览 2 条、更新 1 条、日志 1 条…），浏览器对
  // 同一主机的连接数是有上限的，剩下的连接不够用时，普通的保存请求就得排在慢请求
  // 后面 —— 表现为「添加/移除目录要等上一个请求超时（约 10 秒）」。
  // 停用时断开、回到页面时重连：后端的每个流在连接建立时都会补发完整快照。
  onDeactivated(() => {
    deactivated = true
    pause()
  })
  onActivated(() => {
    deactivated = false
    if (paused) {
      resume()
      return
    }
    // 连接可能仍 open、但已被网关/中继静默停更：回到页面时立即重建拿新快照。
    // 只在配置了 idleTimeoutMs 的流上这样做，避免每次切页都重连日志等长流。
    if (idleTimeoutMs > 0 && Date.now() - lastEventAt >= idleTimeoutMs) restart()
  })

  return { start, stop, restart, connected: connected as Ref<boolean> }
}
