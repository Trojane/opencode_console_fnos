// 目录页「授权目录列表」的过滤规则。
//
// 为什么要过滤：飞牛原生的目录选择器（sdk.pickUserFile）在选目录的同时必然把该目录
// 授权给本应用（这是应用拿到读写权限的唯一途径，平台也没有撤销授权的方法）。于是把
// 某个目录设为备份目录之后，它会同时出现在「已授权目录」里 —— 用户看到的现象就是
// 「点了一下修改，结果多出来一张卡」。
//
// 规则：
//   - 备份目录的「所选目录」(backupBase) 只在备份卡片上展示，从授权列表里排除；
//   - 备份的实际落点（<所选目录>/opencode备份）不过滤 —— 用户显式把它添加为工作目录时
//     仍要出现（路径和备份目录相同是允许的，两者语义不同）；
//   - 例外：被排除的目录若正好是当前工作目录，则保留，否则用户没有入口清除工作目录。

export interface DirectoryFilterInput {
  paths: string[]
  backupBase: string
  workspace?: string
}

// 平台回传的路径可能带尾斜杠，直接用 === 会漏判。
export function normalizeDirPath(p: string): string {
  return p.replace(/\/+$/, '')
}

export function sameDirPath(a: string, b: string): boolean {
  if (!a || !b) return false
  return normalizeDirPath(a) === normalizeDirPath(b)
}

export function visibleDirectories(input: DirectoryFilterInput): string[] {
  const { paths, backupBase, workspace = '' } = input
  return paths.filter((p) => sameDirPath(p, workspace) || !sameDirPath(p, backupBase))
}