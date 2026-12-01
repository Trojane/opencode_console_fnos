import { describe, expect, it } from 'vitest'
import { sameDirPath, visibleDirectories } from './directoryFilter'

describe('visibleDirectories', () => {
  it('把备份目录的所选目录从授权列表里排除', () => {
    const out = visibleDirectories({
      paths: ['/vol1/1000/workspace', '/vol2/movies'],
      backupBase: '/vol1/1000/workspace',
    })
    expect(out).toEqual(['/vol2/movies'])
  })

  it('备份的实际落点仍显示：用户可把它显式添加为工作目录', () => {
    const out = visibleDirectories({
      paths: ['/vol1/1000/workspace', '/vol1/1000/workspace/opencode备份'],
      backupBase: '/vol1/1000/workspace',
    })
    expect(out).toEqual(['/vol1/1000/workspace/opencode备份'])
  })

  it('尾斜杠不影响判断', () => {
    const out = visibleDirectories({
      paths: ['/vol1/1000/workspace/'],
      backupBase: '/vol1/1000/workspace',
    })
    expect(out).toEqual([])
  })

  it('该路径正好是当前工作目录时保留', () => {
    const out = visibleDirectories({
      paths: ['/vol1/1000/workspace'],
      backupBase: '/vol1/1000/workspace',
      workspace: '/vol1/1000/workspace',
    })
    expect(out).toEqual(['/vol1/1000/workspace'])
  })

  it('未设置备份目录时原样返回', () => {
    const paths = ['/vol1/a', '/vol1/b']
    expect(visibleDirectories({ paths, backupBase: '' })).toEqual(paths)
  })
})

describe('sameDirPath', () => {
  it('忽略尾部斜杠', () => {
    expect(sameDirPath('/vol1/a/', '/vol1/a')).toBe(true)
    expect(sameDirPath('/vol1/a', '/vol1/b')).toBe(false)
  })

  it('空串永远不相等', () => {
    expect(sameDirPath('', '')).toBe(false)
    expect(sameDirPath('/vol1/a', '')).toBe(false)
  })
})