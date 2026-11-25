import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { api, type ConsolePlugin } from '@/serverapi'

// 控制台插件 store：缓存「内置 / 已安装插件」与当前生效的 features。
//
// 侧边栏靠 features 决定显示哪些页签（例如 installed 里的 opencode-fnos-advanced
// 带 features:["directories"]，才出现「目录」）。列表在应用启动时拉一次，
// 插件页安装/卸载后再强制刷新，所以装完立刻能看到页签出现/消失，不用重启。
export const useConsolePluginsStore = defineStore('consolePlugins', () => {
  const plugins = ref<ConsolePlugin[]>([])
  const features = ref<Record<string, boolean>>({})
  const installDir = ref('')
  const builtinDir = ref('')
  const loading = ref(false)
  // loaded 用来区分「还没拉到」与「拉到了但什么都没装」：
  // 前者不能因为 features 为空就把页签藏起来（否则首帧会闪一下消失）。
  const loaded = ref(false)

  async function load(force = false) {
    if (loading.value) return
    if (loaded.value && !force) return
    loading.value = true
    try {
      const p = await api.consolePlugins()
      plugins.value = p.plugins || []
      features.value = p.features || {}
      installDir.value = p.installDir || ''
      builtinDir.value = p.builtinDir || ''
      loaded.value = true
    } catch {
      // 老后端没有这个接口时静默降级：页签按「全部显示」处理（见 hasFeature）
      loaded.value = false
    } finally {
      loading.value = false
    }
  }

  // 还没拉到插件列表时一律返回 true：宁可先显示，也不要让已有功能闪没
  function hasFeature(name: string): boolean {
    if (!loaded.value) return true
    return features.value[name] === true
  }

  const installed = computed(() => plugins.value.filter((p) => p.installed))

  async function install(id: string) {
    await api.installConsolePlugin(id)
    await load(true)
  }

  async function uninstall(id: string) {
    await api.uninstallConsolePlugin(id)
    await load(true)
  }

  async function upload(file: File) {
    await api.uploadConsolePlugin(file)
    await load(true)
  }

  async function installFromPath(path: string) {
    await api.installConsolePluginPath(path)
    await load(true)
  }

  return {
    plugins,
    features,
    installDir,
    builtinDir,
    loading,
    loaded,
    installed,
    hasFeature,
    load,
    install,
    uninstall,
    upload,
    installFromPath
  }
})
