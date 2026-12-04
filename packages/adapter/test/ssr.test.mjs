import test from 'node:test'
import assert from 'node:assert/strict'
import { readSSRContext, SSR_CONTEXT_HEADER } from '../dist/index.js'

test('readSSRContext decodes valid base64url JSON and ignores invalid/missing headers', () => {
  const payload = Buffer.from(JSON.stringify({ id: 42, email: 'a@b.com' }), 'utf8').toString('base64url')
  const headers = new Headers({ [SSR_CONTEXT_HEADER]: payload })

  assert.deepEqual(readSSRContext(headers), { id: 42, email: 'a@b.com' })
  assert.equal(readSSRContext(new Headers()), null)
  assert.equal(readSSRContext(new Headers({ [SSR_CONTEXT_HEADER]: 'not-valid-json' })), null)
})
