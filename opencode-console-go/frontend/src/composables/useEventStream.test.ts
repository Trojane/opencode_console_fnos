// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, defineComponent, h, KeepAlive, nextTick, ref, type Ref } from 'vue'
import { useEventStream } from './useEventStream'

// 页面都在 <KeepAlive> 里：切走的页面只是停用、不会卸载。流若在停用后还挂着，
// 访问过的页面越多同时开着的 SSE 就越多，浏览器对同一主机的连接数被占满后，
// 普通的保存请求就得排队 —— 目录页「添加/移除要等 10 秒」的一种成因。
// 这里验证：停用即断开、回到页面重连、停用期间不会被重新打开、卸载后彻底关闭。

class FakeEventSource {
  static instances: FakeEventSource[] = []
  closed = false
  onopen: (() => void) | null = null
  onerror: (() => void) | null = null
  listeners: string[] = []
  constructor(public url: string) {
    FakeEventSource.instances.push(this)
  }
  addEventListener(event: string) {
    this.listeners.push(event)
  }
  close() {
    this.closed = true
  }
}

// 组件在 KeepAlive 里停用后模板 ref 会被置空，所以用模块级的句柄拿组件内部状态。
const state: { connected: Ref<boolean> | null; setUrl: ((v: string) => void) | null; setups: number } = {
  connected: null,
  setUrl: null,
  setups: 0
}

const StreamPage = defineComponent({
  name: 'StreamPage',
  setup() {
    const url = ref('/api/stream?a')
    const s = useEventStream(url, { update: () => {} })
    s.start()
    state.setups++
    state.connected = s.connected
    state.setUrl = (v: string) => {
      url.value = v
    }
    return () => h('div')
  }
})

const OtherPage = defineComponent({
  name: 'OtherPage',
  render: () => h('p')
})

async function mountApp() {
  const show = ref(true)
  const host = document.createElement('div')
  document.body.appendChild(host)
  const app = createApp({
    render: () =>
      h(KeepAlive, null, {
        default: () => (show.value ? h(StreamPage, { key: 'stream' }) : h(OtherPage, { key: 'other' }))
      })
  })
  app.mount(host)
  await nextTick()
  return {
    app,
    leave: async () => {
      show.value = false
      await nextTick()
    },
    back: async () => {
      show.value = true
      await nextTick()
    }
  }
}

const open = () => FakeEventSource.instances.filter((s) => !s.closed).length

describe('useEventStream inside KeepAlive', () => {
  beforeEach(() => {
    FakeEventSource.instances = []
    state.setups = 0
    vi.stubGlobal('EventSource', FakeEventSource)
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    document.body.innerHTML = ''
  })

  it('断开停用的页面上的流，回到页面时重连', async () => {
    const a = await mountApp()
    expect(FakeEventSource.instances).toHaveLength(1)
    expect(open()).toBe(1)
    FakeEventSource.instances[0].onopen?.()
    expect(state.connected?.value).toBe(true)

    // 切到别的页面：流必须断开，连接数归零
    await a.leave()
    expect(open()).toBe(0)
    expect(state.connected?.value).toBe(false)

    // 回到页面：组件被复用（setup 不重跑），流重新建立
    await a.back()
    expect(state.setups).toBe(1)
    expect(FakeEventSource.instances).toHaveLength(2)
    expect(open()).toBe(1)

    a.app.unmount()
    await nextTick()
    expect(open()).toBe(0)
  })

  it('停用期间不重新打开流（url 变化），回到页面后按新 url 重连', async () => {
    const a = await mountApp()
    await a.leave()
    expect(open()).toBe(0)

    state.setUrl?.('/api/stream=b')
    await nextTick()
    await nextTick()
    // 停用中：url 变化触发的重建被推迟，不新开连接
    expect(FakeEventSource.instances).toHaveLength(1)
    expect(open()).toBe(0)

    await a.back()
    expect(FakeEventSource.instances).toHaveLength(2)
    expect(open()).toBe(1)
    expect(FakeEventSource.instances[1].url).toBe('/api/stream=b')

    a.app.unmount()
    await nextTick()
    expect(open()).toBe(0)
  })

  it('连接 open 但长时间没有事件时主动重连（静默停更看门狗）', async () => {
    vi.useFakeTimers()
    const IdlePage = defineComponent({
      name: 'IdlePage',
      setup() {
        const s = useEventStream(
          '/api/stream',
          { status: () => {} },
          { idleTimeoutMs: 5000, pauseWhenHidden: false }
        )
        s.start()
        return () => h('div')
      }
    })
    const host = document.createElement('div')
    document.body.appendChild(host)
    const app = createApp({ render: () => h(IdlePage) })
    app.mount(host)
    await nextTick()

    expect(FakeEventSource.instances).toHaveLength(1)
    const first = FakeEventSource.instances[0]
    first.onopen?.()

    // 连接一直是 open，但没有任何事件：5 秒后看门狗应主动关掉它并安排重连。
    vi.advanceTimersByTime(6000)
    expect(first.closed).toBe(true)
    vi.advanceTimersByTime(1000)
    expect(FakeEventSource.instances).toHaveLength(2)
    expect(open()).toBe(1)

    app.unmount()
    await nextTick()
    vi.useRealTimers()
  })
})
