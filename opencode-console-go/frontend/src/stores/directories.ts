// directories.ts —— 目录页卡片状态（1.0.25 起卡片与平台授权解耦）
//
// 卡片表由后端维护（AppConfig.Cards）：平台授权只表示「这个目录本应用能读写」，
// 选择器每选一次目录都必然产生一条授权。若把授权直接当卡片，改一次备份目录就会
// 凭空多出一张用户从没添加过的卡。现在：
//   - 「添加」→ POST 一张卡
//   - 「修改备份目录」→ 只改 base，不产生卡片
//   - 「移除」→ DELETE 这一张；后端仅当该路径已无卡且非 base/工作目录时才撤销授权
// 同一路径允许多张卡，所以卡片带 id，前端不能用 path 当 key。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { api, type DirectoryCard } from '@/serverapi'
import { useToastStore } from '@/stores/toast'
import { uiErrText, uiText, useI18n } from '@/composables/useI18n'

// fnOS 侧的业务失败是 **HTTP 200 + {ok:false, error|msg}**（见 backend/admin.go 的 handleFnos），
// 只有非 2xx 才会被 serverapi 的 request() 抛出。不判 ok === false 就会把失败当成功：
// 拉取失败显示成「暂无授权目录」、删除失败卡片照样消失。
// serverapi 的返回类型里个别分支没声明 error 字段（不改那个文件），这里用局部类型断言取用。
// 后端 /api/fnos/* 的失败响应是 200 + ok:false + error，并带 code/params（见 backend/uimsg.go）：
// 有 code 的前端走 i18n，其余（平台诊断）原样显示。
type FnosResult = {
  ok?: boolean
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

  const toast = useToastStore()
  const { t } = useI18n()

  function uniquePaths(): string[] {
    return [...new Set(cards.value.map((c) => c.path))]
  }

  async function load() {
    loading.value = true
    try {
      const p = (await api.fnosUserAccess(uid.value)) as unknown as FnosResult
      if (p.ok === false) {
        // 失败时**不动**本地卡片：否则页面会从「有目录」变成「暂无授权目录」，误导用户
        toast.show(uiText(p.error, p, p.msg || t('directory_load_failed')), 'error')
        return
      }
      cards.value = p.cards || []
      // 语义路径只是卡片上的辅助信息，不要 await：慢网络下一次转换可能好几秒，
      // 期间加载态会把卡片整个挡住（模板里 loading 与卡片是 v-if/v-else）。
      if (cards.value.length > 0) void convertPaths(uniquePaths())
    } catch (e) {
      toast.show(uiErrText(e, t('common_op_failed')), 'error')
    } finally {
      loading.value = false
    }
  }

  async function convertPaths(rawPaths: string[]) {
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
        // 转换失败不影响路径列表本身，保留既有映射（不要清空成「没有语义路径」）
        toast.show(uiText(result.error, result, result.msg || t('directory_convert_failed')), 'error')
        return
      }
      if (result?.result) {
        const map: Record<string, string> = {}
        result.result.forEach((item) => {
          map[item.path] = item.semanticPath
        })
        convertedPaths.value = map
      }
    } catch (e) {
      console.warn('路径转换失败:', e)
    }
  }

  // 「添加目录」：选择器已经完成平台授权，这里只登记一张卡片。
  // 返回是否成功，调用方据此决定要不要提示成功。
  async function add(path: string): Promise<boolean> {
    try {
      const r = (await api.fnosAddUserAccess(uid.value, path)) as unknown as FnosResult
      if (r.ok === false) {
        toast.show(uiText(r.error, r, r.msg || t('directory_add_failed')), 'error')
        return false
      }
      cards.value = r.cards || []
      // 同上：先让卡片出现，语义路径在后台补
      void convertPaths(uniquePaths())
      return true
    } catch (e) {
      toast.show(uiErrText(e, t('common_op_failed')), 'error')
      return false
    }
  }

  // 「移除卡片」：只删这一张（按 id）。同路径还有别的卡时后端不会撤销平台授权。
  async function remove(card: DirectoryCard): Promise<boolean> {
    try {
      const r = (await api.fnosDeleteUserAccess(uid.value, card)) as unknown as FnosResult
      if (r.ok === false) {
        // 删除失败时保留卡片（本地列表不动），并说明原因
        toast.show(uiText(r.error, r, r.msg || t('directory_remove_failed')), 'error')
        return false
      }
      cards.value = r.cards || []
      return true
    } catch (e) {
      toast.show(uiErrText(e, t('common_op_failed')), 'error')
      return false
    }
  }

  return { cards, paths, convertedPaths, loading, uid, load, add, remove }
})
