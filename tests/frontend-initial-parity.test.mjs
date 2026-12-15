import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import vm from 'node:vm'

const require = createRequire(new URL('../frontend/package.json', import.meta.url))
const ts = require('typescript')

function extractFunctions(file, names) {
  const text = readFileSync(new URL('../frontend/src/' + file, import.meta.url), 'utf8').split('</script>')[0]
  const parsed = ts.createSourceFile(file + '.ts', text.slice(text.indexOf('>') + 1), ts.ScriptTarget.Latest, true)
  return names.map(name => {
    const fn = parsed.statements.find(node => ts.isFunctionDeclaration(node) && node.name?.text === name)
    assert.ok(fn, `${file}: missing ${name}`)
    return ts.transpileModule(fn.getText(parsed), { compilerOptions: { target: ts.ScriptTarget.ES2022 } }).outputText
  }).join('\n')
}

test('ResearchChart renders MACD DIF, DEA, colored histogram, and 20-period support/resistance markLines', () => {
  const drawCode = extractFunctions('components/ResearchChart.vue', ['draw'])
  const renders = []
  const palette = {
    value: {
      up: '#bf3545', down: '#227a57', ma5: '#3366cc', ma10: '#9955cc', ma20: '#cc8822', ma60: '#667788',
      accentText: '#227a57', text: '#111111', muted: '#666666', border: '#dddddd', surface: '#ffffff',
      surfaceElevated: '#ffffff', surfaceSoft: '#f5f7f6',
    },
  }
  const context = {
    root: { value: {} },
    hasData: { value: true },
    chart: { setOption: value => renders.push(value) },
    props: {
      kind: 'candle',
      indicator: 'macd',
      support: 10.2,
      resistance: 12.8,
      bars: [
        { ts: '2026-01-01', open: 10.5, close: 11.0, low: 10.2, high: 11.2, volume: 100 },
        { ts: '2026-01-02', open: 11.0, close: 12.0, low: 10.9, high: 12.8, volume: 200 },
      ],
      indicators: [
        { ma5: 10.8, ma10: 10.6, ma20: 10.5, ma60: 10.4, dif: 0.12, dea: 0.08, macd: 0.08 },
        { ma5: 11.4, ma10: 11.0, ma20: 10.7, ma60: 10.5, dif: 0.05, dea: 0.09, macd: -0.08 },
      ],
    },
    appearancePalette: palette,
    mixColor: a => a,
    compact: String,
  }
  vm.runInNewContext(drawCode + '\nglobalThis.draw = draw', context)
  context.draw()
  const opt = renders.at(-1)
  assert.equal(opt.series[0].name, '不复权OHLC')
  assert.equal(opt.series[0].markLine.data.length, 2)
  assert.equal(opt.series[0].markLine.data[0].yAxis, 10.2)
  assert.equal(opt.series[0].markLine.data[1].yAxis, 12.8)
  const macdBar = opt.series.find(s => s.name === 'MACD')
  const difLine = opt.series.find(s => s.name === 'DIF')
  const deaLine = opt.series.find(s => s.name === 'DEA')
  assert.ok(macdBar && difLine && deaLine, 'MACD bar, DIF, and DEA series should all render')
  assert.equal(macdBar.type, 'bar')
  assert.equal(macdBar.data[0].itemStyle.color, '#bf3545')
  assert.equal(macdBar.data[1].itemStyle.color, '#227a57')
  assert.deepEqual(difLine.data, [0.12, 0.05])
  assert.deepEqual(deaLine.data, [0.08, 0.09])
})

test('App runBacktest polls queued public-mode experiment until completion and handles failures without crashing', async () => {
  const code = extractFunctions('App.vue', ['runBacktest'])
  const makeState = (postResponse, pollResponses) => {
    let pollIdx = 0
    const notices = []
    const state = {
      backtestRun: 0,
      backtestPending: { value: null },
      selectedBacktest: { value: null },
      experiments: { value: [] },
      error: { value: '' },
      testParams: { value: { instrument_id: 'SH:600000', initial_cash: 10000, fast: 5, slow: 20, train_ratio: 0.7, stop_loss_pct: 0.05, strict: true, start_date: '', end_date: '' } },
      action: async fn => fn(),
      confirmForUser: async () => true,
      notify: msg => notices.push(msg),
      notices,
      post: async () => postResponse,
      api: async path => {
        if (path.startsWith('/me/experiments/')) return pollResponses[Math.min(pollIdx++, pollResponses.length - 1)]
        if (path === '/backtests/bt-99') return { id: 'bt-99', summary: { return_pct: 4.2, max_drawdown_pct: 1.5, round_trips: 2, win_rate_pct: 50, fees: 10 }, full: { equity: [], trades: [] }, params: state.testParams.value }
        if (path === '/backtests') return [{ id: 'bt-99' }]
        throw new Error('unexpected api ' + path)
      },
      setTimeout: fn => { fn(); return 0 },
      encodeURIComponent,
    }
    vm.runInNewContext(code + '\nglobalThis.runBacktest = runBacktest', state)
    return state
  }

  // Public queued -> running -> success
  const ok = makeState(
    { id: 'exp-1', status: 'queued' },
    [{ id: 'exp-1', status: 'running' }, { id: 'exp-1', status: 'success', result_id: 'bt-99' }],
  )
  await ok.runBacktest()
  assert.equal(ok.backtestPending.value, null)
  assert.equal(ok.selectedBacktest.value.id, 'bt-99')
  assert.equal(ok.experiments.value.length, 1)
  assert.equal(ok.error.value, '')
  assert.ok(ok.notices.some(n => n.includes('已归档')))

  // Public queued -> failed
  const fail = makeState(
    { id: 'exp-2', status: 'queued' },
    [{ id: 'exp-2', status: 'failed', error_code: 'EVIDENCE_OR_DATA_INSUFFICIENT' }],
  )
  await fail.runBacktest()
  assert.equal(fail.backtestPending.value, null)
  assert.equal(fail.selectedBacktest.value, null)
  assert.match(fail.error.value, /可靠性门槛或历史数据不足/)

  // Local synchronous mode
  const syncRes = { id: 'bt-local', summary: { return_pct: 1.0 }, full: { equity: [], trades: [] } }
  const local = makeState(syncRes, [])
  await local.runBacktest()
  assert.equal(local.selectedBacktest.value.id, 'bt-local')
  assert.equal(local.backtestPending.value, null)
})

test('PublicApp savePreferences confirms risky edits and parseImportedPreferences filters v2.0.0 settings', async () => {
  const code = extractFunctions('PublicApp.vue', ['savePreferences', 'parseImportedPreferences'])
  const base = {
    budget: 1000,
    min_daily_amount: 1000000,
    max_risk_age_hours: 24,
    morning_enabled: false,
    closing_enabled: false,
    weekly_enabled: false,
    automatic_ai: false,
    task_failure_email_enabled: false,
    report_email_enabled: false,
    morning_time: '08:00',
    closing_time: '16:00',
    weekly_time: '20:00',
    fees: {
      stock_commission: 0.0003,
      stock_minimum: 5,
      etf_commission: 0.0003,
      etf_minimum: 5,
      stock_transfer: 0.00001,
      stock_stamp_sell: 0.0005,
      slippage_bps: 5,
      confirmed: false,
      note: 'default',
    },
  }
  const makeState = confirmAnswer => {
    const confirms = []
    const puts = []
    const state = {
      PREF_KEYS: ['budget', 'min_daily_amount', 'max_risk_age_hours', 'morning_enabled', 'closing_enabled', 'weekly_enabled', 'automatic_ai', 'task_failure_email_enabled', 'report_email_enabled', 'morning_time', 'closing_time', 'weekly_time'],
      FEE_KEYS: ['stock_commission', 'stock_minimum', 'etf_commission', 'etf_minimum', 'stock_transfer', 'stock_stamp_sell', 'slippage_bps', 'confirmed', 'note'],
      preferences: { value: structuredClone(base) },
      preferencesBaseline: { value: JSON.stringify(base) },
      askConfirm: async msg => { confirms.push(msg); return confirmAnswer },
      action: async fn => fn(),
      api: async (path, opts) => { puts.push({ path, body: JSON.parse(opts.body) }); return JSON.parse(opts.body) },
      confirms,
      puts,
    }
    vm.runInNewContext(code + '\nglobalThis.savePreferences = savePreferences; globalThis.parseImportedPreferences = parseImportedPreferences', state)
    return state
  }

  // Budget change cancelled by user -> no PUT
  const declined = makeState(false)
  declined.preferences.value.budget = 800
  await declined.savePreferences()
  assert.equal(declined.confirms.length, 1)
  assert.equal(declined.puts.length, 0)

  // Budget change confirmed -> PUT succeeds and updates baseline
  const accepted = makeState(true)
  accepted.preferences.value.budget = 800
  await accepted.savePreferences()
  assert.equal(accepted.confirms.length, 1)
  assert.equal(accepted.puts.length, 1)
  assert.equal(JSON.parse(accepted.preferencesBaseline.value).budget, 800)

  // Non-risky schedule time change -> saves directly without confirmation
  const mild = makeState(false)
  mild.preferences.value.morning_time = '08:30'
  await mild.savePreferences()
  assert.equal(mild.confirms.length, 0)
  assert.equal(mild.puts.length, 1)

  // Importing v2.0.0 settings strips unsupported keys (ollama_url, lan_enabled, etc.)
  const v2Export = JSON.stringify({
    ollama_url: 'http://127.0.0.1:11434',
    lan_enabled: true,
    budget: 600,
    morning_time: '07:45',
    fees: { stock_commission: 0.0002, confirmed: true, unknown_fee: 99 },
  })
  const merged = mild.parseImportedPreferences(v2Export, base)
  assert.equal(merged.budget, 600)
  assert.equal(merged.morning_time, '07:45')
  assert.equal(merged.fees.stock_commission, 0.0002)
  assert.equal(merged.fees.confirmed, true)
  assert.equal(merged.report_email_enabled, false)
  const mailed = mild.parseImportedPreferences(JSON.stringify({ report_email_enabled: true }), base)
  assert.equal(mailed.report_email_enabled, true)
  assert.equal(mailed.task_failure_email_enabled, false)
  assert.equal('ollama_url' in merged, false)
  assert.equal('lan_enabled' in merged, false)
  assert.equal('unknown_fee' in merged.fees, false)
  assert.throws(() => mild.parseImportedPreferences('{"unrelated":1}', base), /未找到可导入/)
})
