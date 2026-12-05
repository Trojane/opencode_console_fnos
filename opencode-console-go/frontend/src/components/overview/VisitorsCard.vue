<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from '@/composables/useI18n'
import type { Visitor } from '@/serverapi'
import { formatDateTime } from '@/utils/format'
import { icons } from '@/utils/icons'

// 概览页「登录列表」卡片。数据来自父组件的 SSE（唯一的 visitors 来源），
// 本组件只负责排序、来源标记与「收起时只列 2 条」的折叠。
const props = defineProps<{
  visitors: Visitor[]
  loading: boolean
  /** 正在注销/删除的那一条；只禁用该行按钮。 */
  deletingId: string | null
  /** 活跃会话数量，用于卡片右上角 badge。 */
  activeCount?: number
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

function visitorTone(v: Visitor): string {
  if (isGateway(v)) return 'g-badge-accent'
  if (isDirect(v)) return 'g-badge-info'
  return 'g-badge-neutral'
}

// 预览的会话副标题：「最近活动：4 分钟前 · 68 小时后过期」。
// 网关访问没有独立会话有效期，跟随 fnOS 登录态。
function visitorExpiry(v: Visitor): string {
  if (isGateway(v)) return t('visitor_expiry_gateway')
  const expires = Date.parse(v.expiresAt || '')
  if (Number.isNaN(expires)) return ''
  const hours = Math.max(0, Math.ceil((expires - Date.now()) / 3_600_000))
  return t('visitor_hours_left', { n: hours })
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

// 收起只渲染最近 2 条，其余用「展开其余 N 条」一次性铺开。
//
// 不做列表内部滚动：卡片高度始终随内容走，滚动交给整个页面 —— 手指在卡片上拖动
// 就是正常滚页面，不会被一个只占两行高的滚动容器截住（那正是此前「这块滑不动」的观感来源）。
const COLLAPSED_COUNT = 2
const expanded = ref(false)

const visibleVisitors = computed(() =>
  expanded.value ? sortedVisitors.value : sortedVisitors.value.slice(0, COLLAPSED_COUNT)
)
const hiddenCount = computed(() => Math.max(sortedVisitors.value.length - COLLAPSED_COUNT, 0))

// 记录被删/过期清理到只剩 2 条以内时，别停在「展开」状态：此时没有可收起的内容，
// 按钮该消失而不是留一个点了没反应的「收起」。
watch(
  () => sortedVisitors.value.length,
  (n) => {
    if (n <= COLLAPSED_COUNT) expanded.value = false
  }
)
</script>

<template>
  <!-- ④ 登录列表：与其它卡片同宽（桌面 2×2 的最后一格）。
       收起只列 2 条，展开整份铺开；高度随内容变化，不设内部滚动。 -->
  <section class="g-card p-5 flex flex-col">
    <div class="flex items-start gap-2.5 mb-3.5">
      <span class="g-card-icon"><span class="w-4 h-4 inline-block" v-html="icons.users"></span></span>
      <div class="min-w-0 flex-1">
        <h2 class="text-[15px] font-semibold text-ink leading-snug">{{ t('login_list') }}</h2>
        <p class="text-xs text-ink-faint mt-0.5">{{ t('login_list_desc') }}</p>
      </div>
      <span class="g-badge g-badge-neutral shrink-0">
        {{ t('login_list_active', { n: activeCount ?? visitors.length }) }}
      </span>
    </div>

    <div v-if="loading" class="text-sm text-ink-soft dark:text-[#A8B6C9] py-6 text-center">{{ t('loading') }}</div>

    <div v-else-if="visitors.length === 0" class="text-sm text-ink-faint dark:text-[#8A9BB2] py-6 text-center">
      {{ t('no_visitors') }}
    </div>

    <template v-else>
      <ul class="divide-y divide-line dark:divide-[#222C3D]">
        <li v-for="v in visibleVisitors" :key="v.id" class="py-[11px] first:pt-0.5 last:pb-0">
          <!-- 第一行：名称 + 来源标记（预览的 session-main） -->
          <div class="flex flex-wrap items-center gap-2 mb-1">
            <span class="text-[13.5px] font-semibold text-ink dark:text-white truncate">{{ visitorName(v) }}</span>
            <span class="g-badge shrink-0" :class="visitorTone(v)">
              {{ isDirect(v) ? t('visitor_direct') : isGateway(v) ? t('visitor_gateway') : t('visitor_port') }}
            </span>
          </div>
          <!-- 第二行：最近活动 + 有效期 + 操作按钮（预览的 session-sub） -->
          <div class="flex items-center gap-3">
            <div class="text-[11.5px] text-ink-faint flex-1 min-w-0 truncate">
              {{ t('visitor_recent_activity') }}：{{ formatDateTime(v.lastAccess) }}
              <template v-if="visitorExpiry(v)"> · {{ visitorExpiry(v) }}</template>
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

      <!-- 记录不超过 2 条时没有可折叠的内容，不显示按钮。 -->
      <button
        v-if="hiddenCount > 0 || expanded"
        class="mt-3 self-start text-xs font-medium text-brand hover:underline"
        @click="expanded = !expanded"
      >
        {{ expanded ? t('visitor_collapse') : t('visitor_expand_more', { n: hiddenCount }) }}
      </button>
    </template>
  </section>
</template>
