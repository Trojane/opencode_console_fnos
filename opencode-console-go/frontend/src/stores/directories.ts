// directories.ts —— 目录页卡片状态（1.0.25 起卡片与平台授权解耦）
//
// 卡片表由后端维护（AppConfig.Cards）：平台授权只表示「这个目录本应用能读写」，
// 选择器每选一次目录都必然产生一条授权。若把授权直接当卡片，改一次备份目录就会
// 凭空多出一张用户从没添加过的卡。现在：
//   - 「添加」→ POST 一张卡
//   - 「修改备份目录」→ 只改实际落点，不产生卡片
//   - 「移除」→ DELETE 这一张；后端仅当该路径已无卡且非备份落点/工作目录时才撤销授权
// 同一路径允许多张卡，所以卡片带 id，前端不能用 path 当 key。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { api, type DirectoryCard } from '@/serverapi'
import { useToastStore } from '@/stores/toast'
import { uiErrText, uiText, useI18n } from '@/composables/useI18n'
import { randomId } from '@/utils/randomId'

// fnOS 侧的业务失败是 **HTTP 200 + {ok:false, error|msg}**（见 backend/admin.go 的 handleFnos），
// 只有非 2xx 才会被 serverapi 的 request() 抛出。不判 ok === false 就会把失败当成功：
// 拉取失败显示成「暂无授权目录」、删除失败卡片照样消失。
// serverapi 的返回类型里个别分支没声明 error 字段（不改那个文件），这里用局部类型断言取用。
// 后端 /api/fnos/* 的失败响应是 200 + ok:false + error，并带 code/params（见 backend/uimsg.go）：
// 有 code 的前端走 i18n，其余（平台诊断）原样显示。
type FnosResult = {
  ok?: boolean
  card?: DirectoryCard
  cards?: DirectoryCard[]
  paths?: string[]
  msg?: string
  error?: string
  code?: string
  params?: Record<string, string>
}

export const useDirectoriesStore = defineStore('directories', () => {
  const cards = ref<DirectoryCard[]>([])
  // 兼容既有调用方（判断某路径是否还有卡片）：由卡片表派生，保留重复。
  const paths = computed(() => cards.value.map((c) => c.path))
  const convertedPaths = ref<Record<string, string>>({})
  const loading = ref(false)
  const uid = ref<number>(0)
  // 有卡片正在等后端保存（乐观插入，id 带 pending- 前缀）。
  const saving = computed(() => cards.value.some((c) => c.pending))

  const toast = useToastStore()
  const { t } = useI18n()

  // 列表请求序号：添加/移除一开始就 +1，之前发出的 load 响应直接丢弃，
  // 避免慢网络下旧列表把刚插入的卡片覆盖掉。
  // inflightLoads 单独计数：多个 load 并发时，只有最后一个结束才收起加载态。
  let loadSeq = 0
  let inflightLoads = 0

  function uniquePaths(): string[] {
    // pending 卡还没落盘，路径可能尚未授权，不参与语义路径转换。
    return [...new Set(cards.value.filter((c) => !c.pending).map((c) => c.path))]
  }

  async function load() {
    const seq = ++loadSeq
    inflightLoads++
    loading.value = true
    try {
      const p = (await api.fnosUserAccess(uid.value)) as unknown as FnosResult
      // 已被 add/remove 取代：这次的列表比本地乐观更新旧，不能覆盖。
      if (seq !== loadSeq) return
      if (p.ok === false) {
        // 失败时**不动**本地卡片：否则页面会从「有目录」变成「暂无授权目录」，误导用户
        toast.show(uiText(p.error, p, p.msg || t('directory_load_failed')), 'error')
        return
      }
      const server = p.cards || []
      // 加载与添加并发时，保留还没落盘的卡片；同路径已经在服务端列表里的除外，
      // 避免 POST 已成功、只是响应还没处理时短暂出现两张同路径卡。
      const pending = cards.value.filter(
        (c) => c.pending && !server.some((s) => s.path === c.path)
      )
      cards.value = [...server, ...pending]
      // 语义路径只是卡片上的辅助信息，不要 await：慢网络下一次转换可能好几秒，
      // 期间加载态会把卡片整个挡住（模板里加载卡只在没有卡片时显示）。
      const pathsToConvert = uniquePaths()
      if (pathsToConvert.length > 0) void convertPaths(pathsToConvert)
    } catch (e) {
      if (seq === loadSeq) toast.show(uiErrText(e, t('common_op_failed')), 'error')
    } finally {
      inflightLoads--
      if (inflightLoads === 0) loading.value = false
    }
  }

  async function convertPaths(rawPaths: string[]) {
    if (rawPaths.length === 0) return
    try {
      const language = navigator.language || 'zh-CN'
      const result = (await api.convertPath(rawPaths, language)) as unknown as {
        ok?: boolean
        result?: Array<{ path: string; semanticPath: string }>
        error?: string
        msg?: string
        code?: string
        params?: Record<string, string>
      }
      if (result?.ok === false) {
        // 转换失败不影响路径列表本身，保留既有映射（不要清空成「没有语义路径」）。
        // 语义路径只是界面辅助，失败时静默降级，不弹错误提示打断用户。
        console.warn('路径转换失败:', result.error || result.msg || result.code)
        return
      }
      if (result?.result) {
        // 合并而不是整体替换：并发的两次转换（加载 + 添加）谁后回来都不能
        // 把对方刚补的语义路径冲掉。
        const next = { ...convertedPaths.value }
        result.result.forEach((item) => {
          next[item.path] = item.semanticPath
        })
        convertedPaths.value = next
      }
    } catch (e) {
      console.warn('路径转换失败:', e)
    }
  }

  // 「添加目录」：选择器已经完成平台授权，这里只登记一张卡片。
  // 先乐观插入一张 pending 卡，让界面立刻有反馈；POST 返回后再用服务端列表替换。
  // 返回是否成功，调用方据此决定要不要提示成功。
  async function add(path: string): Promise<boolean> {
    const clean = path.trim()
    if (!clean) return false
    const tempId = `pending-${randomId()}`
    const hadInflightLoad = inflightLoads > 0
    // 让已经在飞的 load 响应失效：否则旧列表会把刚插入的卡覆盖掉。
    loadSeq++
    cards.value = [...cards.value, { id: tempId, path: clean, pending: true }]
    try {
      const r = (await api.fnosAddUserAccess(uid.value, clean)) as unknown as FnosResult
      if (r.ok === false) {
        cards.value = cards.value.filter((c) => c.id !== tempId)
        // 添加期间丢弃了一次列表响应；失败时补拉一次，避免页面缺已有卡片。
        if (hadInflightLoad) void load()
        toast.show(uiText(r.error, r, r.msg || t('directory_add_failed')), 'error')
        return false
      }
      if (r.cards) {
        cards.value = r.cards
      } else {
        // 兼容只返回 card 的后端；别把现有卡片一起清空。
        const added = r.card || { id: tempId, path: clean }
        cards.value = cards.value.map((c) => (c.id === tempId ? { ...added, pending: false } : c))
      }
      // 同 1.0.27：先让卡片出现，语义路径在后台补。
      void convertPaths(uniquePaths())
      return true
    } catch (e) {
      cards.value = cards.value.filter((c) => c.id !== tempId)
      if (hadInflightLoad) void load()
      toast.show(uiErrText(e, t('common_op_failed')), 'error')
      return false
    }
  }

  // 「移除卡片」：只删这一张（按 id）。同路径还有别的卡时后端不会撤销平台授权。
  async function remove(card: DirectoryCard): Promise<boolean> {
    // pending 卡还没落盘，移除没有意义（界面上也不显示操作按钮）。
    if (card.pending) return false
    // 删除开始后，之前发出的列表响应不能把这张卡又放回来。
    loadSeq++
    try {
      const r = (await api.fnosDeleteUserAccess(uid.value, card)) as unknown as FnosResult
      if (r.ok === false) {
        // 删除失败时保留卡片（本地列表不动），并说明原因
        toast.show(uiText(r.error, r, r.msg || t('directory_remove_failed')), 'error')
        return false
      }
      cards.value = r.cards || []
      // 该路径已没有任何卡片时，清掉语义路径缓存，避免以后重新添加时短暂显示旧值。
      if (!cards.value.some((c) => c.path === card.path)) {
        const next = { ...convertedPaths.value }
        delete next[card.path]
        convertedPaths.value = next
      }
      return true
    } catch (e) {
      toast.show(uiErrText(e, t('common_op_failed')), 'error')
      return false
    }
  }

  return { cards, paths, convertedPaths, loading, saving, uid, load, add, remove }
})
