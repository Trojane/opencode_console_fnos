<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from '@/composables/useI18n'
import type { Visitor } from '@/serverapi'
import { formatDateTime } from '@/utils/format'

// 概览页「登录列表」卡片。数据来自父组件的 SSE（唯一的 visitors 来源），
// 本组件只负责排序、来源标记与「收起时只露出 2 条」的视口高度。
const props = defineProps<{
  visitors: Visitor[]
  loading: boolean
  /** 正在注销/删除的那一条；只禁用该行按钮。 */
  deletingId: string | null
}>()

const emit = defineEmits<{ (e: 'remove', id: string): void }>()

const { t } = useI18n()

// 网关访问（飞牛入口）没有 opencode 会话 cookie：列表里标记来源为「网关访问」、
// 显示飞牛用户名与来源 IP（同一个人从不同环境访问飞牛时 IP 不同，各占一条），
// 不显示登录有效期。它没有会话可注销，但可以手动删除这条记录（只清列表、不踢人，
// 该用户再次访问时会重新出现），不必干等闲置超时。
function isGateway(v: Visitor): boolean {
  return v.source === 'gateway'
}

// 端口直连（控制台自动注入 Basic 凭据）：没有 opencode 会话，按 IP 记一条，
// 展示为「端口直连」，不能注销，只能删除记录。
function isDirect(v: Visitor): boolean {
  return v.direct === true
}

// 列表条目「名称」：网关访问是飞牛用户名，端口访问是来源 IP（与列表里显示的保持一致）。
function visitorName(v: Visitor): string {
  return (isGateway(v) ? v.username : v.ip) || ''
}

// 最近访问时间（毫秒）；解析失败按 0 处理，排到最后。
function accessTime(v: Visitor): number {
  const n = Date.parse(v.lastAccess || '')
  return Number.isNaN(n) ? 0 : n
}

// 排序：最近访问在前（列表标题写的就是「最近访问」，用户找的是"刚才那台设备"）。
// 时间相同再按名称、id 兜底：SSE 会随用户连接、注销与过期清理不断重推整份列表，
// 不定序的话同一条记录会不停跳位。
const sortedVisitors = computed(() =>
  [...props.visitors].sort((a, b) => {
    const dt = accessTime(b) - accessTime(a)
    if (dt !== 0) return dt
    const cmp = visitorName(a).localeCompare(visitorName(b), undefined, { numeric: true, sensitivity: 'base' })
    return cmp !== 0 ? cmp : a.id.localeCompare(b.id)
  })
)

// 收起状态下只露出 2 条的高度，其余靠**列表内部滚动**查看（也提供「展开」按钮一次性铺开）。
//
// 为什么是内部滚动而不是只渲染 2 条：手机端此前反馈「这块滑不动」——只渲染 2 条时容器里
// 没有可滚动内容，手指在卡片上拖动既滚不动列表也不往下传，看起来像卡死。现在始终渲染全部
// 记录，收起时把容器高度压到 2 条，滑动就是浏览器原生的滚动，不依赖任何手势接管。
const COLLAPSED_COUNT = 2
const expanded = ref(false)

const visitorCardEl = ref<HTMLElement | null>(null)
const visitorListEl = ref<HTMLElement | null>(null)
const collapsedHeight = ref<number | null>(null)

function measureCollapsedHeight() {
  const el = visitorListEl.value
  // 展开时不限高；没有节点时不动（setup 阶段 immediate 会先跑一次）。
  if (!el || expanded.value) return
  const items = Array.from(el.children) as HTMLElement[]
  if (items.length <= COLLAPSED_COUNT) {
    collapsedHeight.value = null
    return
  }
  let height = 0
  for (let i = 0; i < COLLAPSED_COUNT; i++) {
    // 逐条加上行间分隔线的高度，少算 1px 会留下一条"能滚一点点"的缝隙。
    const el2 = items[i]
    height += el2.getBoundingClientRect().height
    const border = parseFloat(getComputedStyle(el2).borderTopWidth || '0') || 0
    if (i > 0) height += border
  }
  collapsedHeight.value = height > 0 ? Math.ceil(height) : null
}

// 内容/条数变化（初次加载、SSE 推送、删除）后重算；immediate 在 setup 阶段跑一次时
// 节点还没挂载，函数自己会安全返回。
watch(
  () => sortedVisitors.value,
  async () => {
    await nextTick()
    measureCollapsedHeight()
  },
  { immediate: true }
)

// 标签文案长度变化会改变换行与行高（中英切换），单独触发一次重算。
watch(
  () => t('login_list'),
  async () => {
    await nextTick()
    measureCollapsedHeight()
  }
)

// 展开/收起：收起后把列表滚动位置归零，避免下次展开时停在中间。
watch(expanded, async () => {
  await nextTick()
  if (!expanded.value && visitorListEl.value) visitorListEl.value.scrollTop = 0
  measureCollapsedHeight()
})

let visitorResizeObserver: ResizeObserver | null = null

onMounted(() => {
  if (typeof ResizeObserver !== 'undefined' && visitorCardEl.value) {
    visitorResizeObserver = new ResizeObserver(() => measureCollapsedHeight())
    visitorResizeObserver.observe(visitorCardEl.value)
  }
})

onBeforeUnmount(() => {
  visitorResizeObserver?.disconnect()
  visitorResizeObserver = null
})

// 收起视口不能把列表压得比一条还矮（极端窄屏 + 超长 IP 换行时），兜个下限。
const listStyle = computed(() => {
  if (expanded.value || !collapsedHeight.value) return undefined
  return { maxHeight: Math.max(collapsedHeight.value, 120) + 'px' }
})

// 只有「收起 + 记录多于 2 条」时列表才有可滚动内容：此时才启用 overflow 与
// scrollbar-gutter。否则（≤2 条，或已展开铺满）滚动条不该出现 —— 没有可滚的东西
// 却常驻一条 16px 的槽，既难看又让右侧留白比左侧宽。
const scrollable = computed(() => !expanded.value && sortedVisitors.value.length > COLLAPSED_COUNT)
</script>

<template>
  <!-- ④ 登录列表：与其它卡片同宽（桌面 2×2 的最后半格）。
       收起时列表内部可滚动（露出 2 条），展开后整份铺开、由页面滚动。 -->
  <section ref="visitorCardEl" class="g-card g-card-hover p-5 flex flex-col">
    <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('login_list') }}</h2>
    <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1 mb-4">{{ t('login_list_desc') }}</p>

    <div v-if="loading" class="text-sm text-ink-soft dark:text-[#A6A6AD] py-6 text-center">{{ t('loading') }}</div>

    <div v-else-if="visitors.length === 0" class="text-sm text-ink-faint dark:text-[#8A8A92] py-6 text-center">
      {{ t('no_visitors') }}
    </div>

    <template v-else>
      <!-- 滚动容器：touch-pan-y 保证纵向拖动交给原生滚动；overscroll-auto 让滑到尽头后
           手势继续传给页面（而不是被 contain 吞掉）。
           overflow 与滚动条槽只在「收起且还有其余条数」时启用：没有可滚内容时不显示滚动条。 -->
      <ul
        ref="visitorListEl"
        class="divide-y divide-line dark:divide-[#2A2A32] touch-pan-y [-webkit-overflow-scrolling:touch]"
        :class="scrollable
          ? 'overflow-y-auto overscroll-auto [scrollbar-gutter:stable] pr-4 -mr-4'
          : 'overflow-y-visible'"
        :style="listStyle"
      >
        <li v-for="v in sortedVisitors" :key="v.id" class="py-4">
          <!-- 第一行：来源标记 + 身份（端口访问显示来源 IP、网关访问显示飞牛用户名） -->
          <div class="flex items-center gap-2 mb-1">
            <span
              class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium flex-shrink-0"
              :class="isGateway(v)
                ? 'bg-brand/10 text-brand dark:bg-brand/20 dark:text-brand'
                : 'bg-[#E8E8EC] text-ink-soft dark:bg-[#2A2A32] dark:text-[#A6A6AD]'"
            >
              {{ isDirect(v) ? t('visitor_direct') : isGateway(v) ? t('visitor_gateway') : t('visitor_port') }}
            </span>
            <span v-if="isGateway(v) && v.username" class="text-sm font-medium text-ink dark:text-white truncate">{{ v.username }}</span>
            <span v-if="!isGateway(v)" class="font-mono text-sm font-medium text-ink dark:text-white truncate">{{ v.ip }}</span>
          </div>
          <!-- 第二行：信息字段（逐项独立一行）+ 操作按钮。按钮与字段区同行并垂直居中。 -->
          <div class="flex items-center gap-3">
            <div class="grid grid-cols-1 gap-y-1 text-xs text-ink-soft dark:text-[#A6A6AD] flex-1 min-w-0">
              <span v-if="isGateway(v) && v.ip" class="block truncate" :title="v.ip">{{ t('visitor_ip') }}：<span class="text-ink dark:text-[#EDEDF0] font-mono">{{ v.ip }}</span></span>
              <span>{{ t('last_access') }}：<span class="text-ink dark:text-[#EDEDF0]">{{ formatDateTime(v.lastAccess) }}</span></span>
              <span v-if="!isGateway(v) && !isDirect(v)">{{ t('expires_at') }}：<span class="text-ink dark:text-[#EDEDF0]">{{ formatDateTime(v.expiresAt) }}</span></span>
            </div>
            <button
              class="g-btn-danger !h-8 !px-3 !text-xs flex-shrink-0"
              :disabled="deletingId === v.id"
              @click="emit('remove', v.id)"
            >
              {{
                deletingId === v.id
                  ? (isGateway(v) || isDirect(v)) ? t('deleting_record') : t('logging_out')
                  : (isGateway(v) || isDirect(v)) ? t('visitor_delete_record') : t('logout')
              }}
            </button>
          </div>
        </li>
      </ul>

      <!-- 收起时列表内部可滑，但仍给一个「一次看全」的出口。
           记录不超过 2 条时没有可折叠的内容，不显示。 -->
      <button
        v-if="sortedVisitors.length > COLLAPSED_COUNT || expanded"
        class="mt-3 self-start text-xs font-medium text-brand hover:underline"
        @click="expanded = !expanded"
      >
        {{ expanded ? t('visitor_collapse') : t('visitor_expand_more', { n: sortedVisitors.length - COLLAPSED_COUNT }) }}
      </button>
    </template>
  </section>
</template>
