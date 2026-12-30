import { spawnSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import test from 'node:test'

test('offline Panel SQLite filtering, validation and rollback', {
  skip: process.platform !== 'linux',
}, () => {
  const script = fileURLToPath(new URL('./test_slim.py', import.meta.url))
  const result = spawnSync('python3', ['-I', '-B', script, '-v'], { encoding: 'utf8' })
  assert.ifError(result.error)
  assert.equal(result.status, 0, result.stdout + result.stderr)
})
