import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import vm from 'node:vm'

const require = createRequire(new URL('../frontend/package.json', import.meta.url))
const ts = require('typescript')
const source = readFileSync(new URL('../frontend/src/App.vue', import.meta.url), 'utf8')

function markNotificationsReadSource() {
  const script = source.split('</script>')[0]
  const parsed = ts.createSourceFile('App.vue.ts', script.slice(script.indexOf('>') + 1), ts.ScriptTarget.Latest, true)
  const fn = parsed.statements.find(node => ts.isFunctionDeclaration(node) && node.name?.text === 'markNotificationsRead')
  assert.ok(fn, 'App.vue: missing markNotificationsRead')
  return ts.transpileModule(fn.getText(parsed), { compilerOptions: { target: ts.ScriptTarget.ES2022 } }).outputText
}

function harness({ notifications, post, refreshBase }) {
  const notices = []
  const state = {
    unreadNoticeCount: { value: notifications.filter(n => !n.read).length },
    markingNotifications: { value: false },
    notificationError: { value: '' },
    dashboard: { value: { notifications: notifications.map(n => ({ ...n })) } },
    notify: message => notices.push(message),
    notices,
    post,
    refreshBase,
  }
  vm.runInNewContext(markNotificationsReadSource() + '\nglobalThis.markNotificationsRead = markNotificationsRead', state)
  return state
}

test('notification panel marks every visible notice read and explains failure inside the panel', () => {
  assert.match(source, /type="button"[^>]*:disabled="markingNotifications \|\| !unreadNoticeCount"[^>]*@click="markNotificationsRead"/)
  assert.match(source, /notification-error" role="alert"/)
  assert.match(source, /\{ unread: !n\.read \}/)
  assert.match(source, /标记中/)
})

test('mark all read updates the open list before refresh and keeps that state if refresh fails', async () => {
  let refreshed = false
  const state = harness({
    notifications: [{ id: 1, read: 0, message: '未读' }, { id: 2, read: 1, message: '已读' }],
    post: async path => { assert.equal(path, '/notifications/read') },
    refreshBase: async () => { refreshed = true; throw new Error('总览刷新失败') },
  })
  await state.markNotificationsRead()
  assert.equal(refreshed, true)
  assert.deepEqual(state.dashboard.value.notifications.map(n => n.read), [1, 1])
  assert.deepEqual(state.notices, ['通知已全部标为已读'])
  assert.equal(state.notificationError.value, '')
  assert.equal(state.markingNotifications.value, false)
})

test('mark all read leaves the list unchanged and shows the panel error when the request fails', async () => {
  let refreshed = false
  const state = harness({
    notifications: [{ id: 7, read: 0, message: '未读' }],
    post: async () => { throw new Error('请刷新页面后重试') },
    refreshBase: async () => { refreshed = true },
  })
  await state.markNotificationsRead()
  assert.equal(refreshed, false)
  assert.equal(state.dashboard.value.notifications[0].read, 0)
  assert.equal(state.notificationError.value, '请刷新页面后重试')
  assert.deepEqual(state.notices, [])
  assert.equal(state.markingNotifications.value, false)
})

test('mark all read does nothing when nothing is unread or a mark is already running', async () => {
  let posts = 0
  const idle = harness({
    notifications: [{ id: 3, read: 1, message: '已读' }],
    post: async () => { posts += 1 },
    refreshBase: async () => {},
  })
  await idle.markNotificationsRead()
  assert.equal(posts, 0)

  const running = harness({
    notifications: [{ id: 4, read: 0, message: '未读' }],
    post: async () => { posts += 1 },
    refreshBase: async () => {},
  })
  running.markingNotifications.value = true
  await running.markNotificationsRead()
  assert.equal(posts, 0)
  assert.equal(running.dashboard.value.notifications[0].read, 0)
})
