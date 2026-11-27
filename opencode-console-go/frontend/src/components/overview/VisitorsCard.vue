<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from '@/composables/useI18n'
import type { Visitor } from '@/serverapi'
import { formatDateTime } from '@/utils/format'

// 概览页「登录列表」卡片。数据来自父组件的 SSE（唯一的 visitors 来源），
// 本组件只负责排序、来源标记与「折叠 + 内部滚动」。
//
// 2.3.12 起的行为（飞牛客户端内测反馈）：
//   - 默认只展示最近 2 条，其余折叠在一枚「展开其余 N 条」按钮后；
//   - 列表区域**始终**限高并可滚动 —— 之前移动端刻意不限高、靠整页滚动，结果在
//     飞牛 App 的内嵌 WebView 里整页本身不滚动，登录列表就彻底滑不动；
//   - 后端最多保留最近 10 条（见 backend/visitors.go 的 visitorListLimit），
//     这里不再做条数裁剪，只做展示。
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

// 最近访问时间转毫秒。后端是 Go 的 time.Time（RFC3339，时区偏移与小数位都可能不同），
// 直接按字符串比较会在不同偏移下错序，必须解析成时间戳。
function accessTime(v: Visitor): number {
  const ts = Date.parse(v.lastAccess)
  return Number.isNaN(ts) ? 0 : ts
}

// 按「最近访问」倒序：折叠只显示 2 条，因此顺序必须是真正的最近优先；
// 同一时刻（同一批请求）再按名称、id 兜底，保证 SSE 整份重推时不会来回跳位。
const sortedVisitors = computed(() =>
  [...props.visitors].sort((a, b) => {
    const diff = accessTime(b) - accessTime(a)
    if (diff !== 0) return diff
    const cmp = visitorName(a).localeCompare(visitorName(b), undefined, { numeric: true, sensitivity: 'base' })
    return cmp !== 0 ? cmp : a.id.localeCompare(b.id)
  })
)

// 折叠时展示的条数。后端最多保留 10 条，因此「展开」最多再多 8 条。
const VISITOR_COLLAPSED_COUNT = 2
const expanded = ref(false)

const hiddenCount = computed(() => Math.max(0, sortedVisitors.value.length - VISITOR_COLLAPSED_COUNT))
const visibleVisitors = computed(() =>
  expanded.value ? sortedVisitors.value : sortedVisitors.value.slice(0, VISITOR_COLLAPSED_COUNT)
)

// 列表滚动区高度：等于「折叠时那 2 条的实际渲染高度」。高度不能写死像素 ——
// 网关记录只有「IP / 最近访问」两行，端口记录还多一行「登录有效期」，窄屏下文本
// 换行也会改变行高。展开后在同一个高度里滚动，卡片本身不会被越撑越长。
const visitorCardEl = ref<HTMLElement | null>(null)
const visitorListEl = ref<HTMLElement | null>(null)
const visitorListMaxHeight = ref<number | null>(null)

function measureVisitorList() {
  const el = visitorListEl.value
  if (!el) {
    visitorListMaxHeight.value = null
    return
  }
  const items = Array.from(el.children) as HTMLElement[]
  if (!items.length) {
    visitorListMaxHeight.value = null
    return
  }
  let height = 0
  const n = Math.min(VISITOR_COLLAPSED_COUNT, items.length)
  for (let i = 0; i < n; i++) height += items[i].getBoundingClientRect().height
  visitorListMaxHeight.value = Math.ceil(height)
}

// 列表内容/条数变化（初次加载、SSE 推送、删除、展开/折叠）后重算；
// immediate 在 setup 阶段跑一次时节点还没挂载，函数自己会安全返回。
watch(
  () => [visibleVisitors.value, expanded.value],
  async () => {
    await nextTick()
    measureVisitorList()
  },
  { immediate: true }
)

// 条数掉到折叠线以内时自动收起：否则「展开」之后删掉几条，会留下一个没有任何
// 意义的折叠状态（按钮消失、列表却仍是展开的）。
watch(
  () => sortedVisitors.value.length,
  (n) => {
    if (n <= VISITOR_COLLAPSED_COUNT && expanded.value) expanded.value = false
  }
)

// 宽度变化会改变文本换行与行高（栅格列数、侧栏折叠、窗口缩放），需要重新量；
// 切换语言会改变标签长度与换行，而列表被 max-height 固定时卡片尺寸不再变化，
// ResizeObserver 察觉不到，因此单独监听 locale。
watch(
  () => t('login_list'),
  async () => {
    await nextTick()
    measureVisitorList()
  }
)

let visitorResizeObserver: ResizeObserver | null = null

onMounted(() => {
  if (typeof ResizeObserver !== 'undefined' && visitorCardEl.value) {
    visitorResizeObserver = new ResizeObserver(() => measureVisitorList())
    visitorResizeObserver.observe(visitorCardEl.value)
  }
})

onBeforeUnmount(() => {
  visitorResizeObserver?.disconnect()
  visitorResizeObserver = null
})

function toggleExpanded() {
  expanded.value = !expanded.value
  // 收起时把滚动位置归零，否则会停在被折叠掉的那一段里（视口空着、看起来像列表丢了）。
  if (!expanded.value) nextTick().then(() => { if (visitorListEl.value) visitorListEl.value.scrollTop = 0 })
}
</script>

<template>
  <!-- ④ 登录列表：与其它卡片同宽（桌面 2×2 的最后半格），不再独占一行。
       默认只展示最近 2 条，其余折叠；列表区始终限高并内部滚动（移动端也一样 ——
       飞牛 App 的 WebView 里整页不滚动，靠页面滚动会让这张卡片彻底滑不动）。 -->
  <section ref="visitorCardEl" class="g-card g-card-hover p-5 flex flex-col">
    <h2 class="font-display text-base font-semibold text-ink dark:text-white">{{ t('login_list') }}</h2>
    <p class="text-xs text-ink-faint dark:text-[#8A8A92] mt-1 mb-4">{{ t('login_list_desc') }}</p>

    <div v-if="loading" class="text-sm text-ink-soft dark:text-[#A6A6AD] py-6 text-center">{{ t('loading') }}</div>

    <div v-else-if="visitors.length === 0" class="text-sm text-ink-faint dark:text-[#8A8A92] py-6 text-center">
      {{ t('no_visitors') }}
    </div>

    <template v-else>
      <ul
        ref="visitorListEl"
        class="divide-y divide-line dark:divide-[#2A2A32] overflow-y-auto overscroll-contain touch-pan-y pr-4 -mr-4 [scrollbar-gutter:stable]"
        :style="visitorListMaxHeight ? { maxHeight: visitorListMaxHeight + 'px' } : undefined"
      >
        <li v-for="v in visibleVisitors" :key="v.id" class="py-4">
          <!-- 第一行：来源标记 + 身份（端口访问显示来源 IP、网关访问显示飞牛用户名） -->
          <div class="flex items-center gap-2 mb-1">
            <!-- 来源标记：端口访问（带 opencode 会话 cookie，可注销）/ 飞牛网关访问
                 （飞牛 OS 已认证，没有 cookie；记录可手动删除，但不影响该用户继续访问）。 -->
            <span
              class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium flex-shrink-0"
              :class="isGateway(v)
                ? 'bg-brand/10 text-brand dark:bg-brand/20 dark:text-brand'
                : 'bg-[#E8E8EC] text-ink-soft dark:bg-[#2A2A32] dark:text-[#A6A6AD]'"
            >
              {{ isDirect(v) ? t('visitor_direct') : isGateway(v) ? t('visitor_gateway') : t('visitor_port') }}
            </span>
            <!-- 网关访问：附飞牛 OS 用户名；端口访问：紧跟来源 IP -->
            <span v-if="isGateway(v) && v.username" class="text-sm font-medium text-ink dark:text-white truncate">{{ v.username }}</span>
            <span v-if="!isGateway(v)" class="font-mono text-sm font-medium text-ink dark:text-white truncate">{{ v.ip }}</span>
          </div>
          <!-- 第二行：信息字段（逐项独立一行）+ 操作按钮。按钮与字段区同行并垂直居中，
               因此在窄屏下也跟「最近访问 / 登录有效期」处在一个水平线上，不单独占一行。
               端口访问是「注销」（吊销会话），网关访问是「删除记录」（只清列表）。 -->
          <div class="flex items-center gap-3">
            <div class="grid grid-cols-1 gap-y-1 text-xs text-ink-soft dark:text-[#A6A6AD] flex-1 min-w-0">
              <!-- 网关访问的 IP 单列展示（与端口访问一致，用于区分不同访问环境），
                   登录有效期不适用于网关访问（网关已完成认证，没有 opencode 会话）。
                   窄卡片/长 IP（如 IPv6）放不下时按单行省略号截断，悬停可看完整地址。 -->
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
      <!-- 折叠开关：默认只显示最近 2 条，其余藏在这枚按钮后面（后端最多保留 10 条）。 -->
      <button
        v-if="hiddenCount > 0 || expanded"
        class="mt-2 self-start text-xs text-brand hover:underline"
        @click="toggleExpanded"
      >{{ expanded ? t('visitor_collapse') : t('visitor_expand_more', { n: hiddenCount }) }}</button>
    </template>
  </section>
</template>
