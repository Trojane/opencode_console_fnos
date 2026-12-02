import { describe, expect, it } from 'vitest'
import { normalizeBackupPath } from './backupPath'

describe('normalizeBackupPath', () => {
  it('appends the backup folder to a normal directory', () => {
    expect(normalizeBackupPath('/vol1/1000/workspace')).toBe('/vol1/1000/workspace/opencode备份')
  })

  it('ignores trailing slashes', () => {
    expect(normalizeBackupPath('/vol1/1000/workspace///')).toBe('/vol1/1000/workspace/opencode备份')
  })

  it('does not nest when the directory is already the backup folder', () => {
    expect(normalizeBackupPath('/vol1/1000/workspace/opencode备份')).toBe(
      '/vol1/1000/workspace/opencode备份',
    )
  })

  it('handles the filesystem root', () => {
    expect(normalizeBackupPath('/')).toBe('/opencode备份')
  })

  it('returns an empty string for an empty selection', () => {
    expect(normalizeBackupPath('   ')).toBe('')
  })
})
