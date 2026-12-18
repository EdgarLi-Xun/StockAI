import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const app = readFileSync(new URL('../frontend/src/App.vue', import.meta.url), 'utf8')
const initialize = app.slice(app.indexOf('async function initialize'), app.indexOf('async function login'))
const modelStatus = app.slice(app.indexOf('function refreshModelStatus'), app.indexOf('async function initialize'))

test('the first screen does not wait for model health', () => {
  assert.match(modelStatus, /api\('\/model\/health'\)/)
  assert.doesNotMatch(modelStatus, /await\s+api\('\/model\/health'\)/)
  assert.match(initialize, /refreshModelStatus\(\)/)
  assert.doesNotMatch(initialize, /await\s+refreshModelStatus\(\)/)
  assert.doesNotMatch(initialize, /Promise\.allSettled\(\[[^\]]*\/model\/health/)
  assert.match(initialize, /ready\.value = true/)
  assert.match(initialize, /loading\.value = false/)
})

const publicApp = readFileSync(new URL('../frontend/src/PublicApp.vue', import.meta.url), 'utf8')
const boot = publicApp.slice(publicApp.indexOf('onMounted(async'), publicApp.indexOf("onMounted(() => window.addEventListener('stockai-auth-required'"))

test('saved-login lookup waits only when the login form is shown', () => {
  assert.match(boot, /Promise\.all\(\[api\('\/auth\/csrf'\), refreshUser\(\), setupRequest\]\)/)
  assert.match(boot, /if \(!user\.value\) \{\s*credentialSupport\.value = await loginCredentialSupport\(\)/)
  assert.match(boot, /if \(needsSetup\.value\)/)
  assert.match(boot, /Promise\.all\(\[api\('\/auth\/csrf'\), loginCredentialSupport\(\)\]\)/)
  assert.doesNotMatch(boot, /await refreshUser\(\);\s*credentialSupport\.value = await loginCredentialSupport\(\)/)
  assert.match(boot, /if \(e\.status !== 401 && e\.status !== 403\) throw e/)
})
