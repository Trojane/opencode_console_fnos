// 备份落点统一在用户选择的目录下加一层 opencode备份（与后端 normalizeBackupDir 一致）。
// 选择器可能返回父目录，也可能直接返回已经叫 opencode备份 的目录；两种都归一到同一个
// 实际路径，避免保存值一会儿是 base、一会儿是 actual。
export const BACKUP_DIR_NAME = 'opencode备份'

export function normalizeBackupPath(selected: string): string {
  const trimmed = selected.trim()
  if (!trimmed) return ''
  const clean = trimmed.replace(/\/+$/, '') || '/'
  if (clean === '/') return `/${BACKUP_DIR_NAME}`
  const base = clean.slice(clean.lastIndexOf('/') + 1)
  return base === BACKUP_DIR_NAME ? clean : `${clean}/${BACKUP_DIR_NAME}`
}
