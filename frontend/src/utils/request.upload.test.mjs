import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'

// Execute the actual helper with an injected transport, without browser auth/i18n.
const source = ts.createSourceFile('request.ts', readFileSync(new URL('./request.ts', import.meta.url), 'utf8'), ts.ScriptTarget.Latest, true)
const helper = source.statements.find(node => ts.isFunctionDeclaration(node) && node.name?.text === 'postUpload')
assert.ok(helper)
const javascript = ts.transpileModule(helper.getText(source).replace(/^export /, ''), {
  compilerOptions: { target: ts.ScriptTarget.ES2022 },
}).outputText
function load(post) {
  return vm.runInNewContext(javascript + '\npostUpload', {
    instance: { post }, generateRandomString: () => 'request-id',
  })
}

test('session attachments get one hour; other multipart routes retain ten minutes', async () => {
  const upload = load(async (url, data, config) => config)
  for (const url of ['/api/v1/sessions/new-project/attachments', '/api/v1/sessions/another-project/attachments?parser=pdf']) {
    assert.equal((await upload(url)).timeout, 3600000)
  }
  for (const url of ['/api/v1/knowledge-bases/k/files', '/api/v1/sessions/x/attachments/other', '/api/v1/sessions//attachments']) {
    assert.equal((await upload(url)).timeout, 600000)
  }
})

test('explicit timeout, headers, cancellation and progress survive unchanged', async () => {
  const upload = load(async (url, data, config) => ({ data, config }))
  const data = new FormData()
  const controller = new AbortController()
  const progress = () => {}
  const fallback = () => {}
  const result = await upload('/api/v1/sessions/test/attachments', data, progress, {
    timeout: 1234, signal: controller.signal, headers: { Authorization: 'test-only' }, onUploadProgress: fallback,
  })
  assert.equal(result.data, data)
  assert.equal(result.config.timeout, 1234)
  assert.equal(result.config.signal, controller.signal)
  controller.abort()
  assert.equal(result.config.signal.aborted, true)
  assert.equal(result.config.onUploadProgress, progress)
  assert.equal(result.config.headers.Authorization, 'test-only')
  assert.equal(result.config.headers['Content-Type'], 'multipart/form-data')
  assert.equal((await upload('/other', {}, undefined, { onUploadProgress: fallback })).config.onUploadProgress, fallback)
})

test('transport failure is rejected without retry or fabricated success', async () => {
  let calls = 0
  const failure = new Error('upload interrupted')
  const upload = load(async () => { calls++; throw failure })
  await assert.rejects(upload('/api/v1/sessions/test/attachments'), error => error === failure)
  assert.equal(calls, 1)
})
