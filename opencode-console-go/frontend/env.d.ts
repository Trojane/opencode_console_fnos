/// <reference types="vite/client" />

// 编译期常量，由 vite.config.ts 的 define 注入。
// 控制台版本号（构建时从 opencode-console-fpk/manifest 注入）。
declare const __APP_VERSION__: string

declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  // Vue 官方推荐的 SFC 类型签名就是空对象泛型，这里保留语义并局部豁免规则。
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  const component: DefineComponent<{}, {}, any>
  export default component
}