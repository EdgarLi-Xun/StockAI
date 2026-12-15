<script setup lang="ts">
defineProps<{ action: any, disabled: boolean }>()
defineEmits<{ apply: [] }>()
const value = (v: any) => typeof v === 'boolean' ? (v ? '开启' : '关闭') : v === null || v === undefined || v === '' ? '—' : String(v)
const money = (v: any) => v === null || v === undefined ? '—' : Number(v).toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
const pct = (v: any) => v === null || v === undefined ? '—' : (Number(v) > 0 ? '+' : '') + Number(v).toFixed(2) + '%'
const dir = (v: any) => v === null || v === undefined || Number(v) === 0 ? '' : Number(v) > 0 ? 'up' : 'down'
const holding = (action: any) => action.quantity != null
const applyLabel = (action: any) => action.kind === 'preferences' ? '应用配置' : action.kind === 'add_alert' ? '添加提醒' : action.kind === 'add_journal' ? '保存判断' : action.kind === 'add_topic' ? '创建课题' : action.kind === 'add_experiment' ? '加入实验队列' : action.already_exists && !holding(action) ? '已在自选中' : action.already_exists ? '更新持仓' : '添加到自选'
</script>

<template>
  <section class="assistant-action" :class="{ 'is-applied': !!action.applied_at }" :aria-label="action.title">
    <header class="assistant-action-head"><strong>{{ action.title }}</strong><span :class="['tag', action.applied_at ? 'green' : '']">{{ action.applied_at ? '已应用' : '待确认方案' }}</span></header>
    <dl v-if="action.kind === 'preferences'" class="assistant-action-changes">
      <template v-for="change in action.changes" :key="change.field">
        <dt>{{ change.label }}</dt><dd>{{ value(change.before) }} → <b>{{ value(change.after) }}</b></dd>
      </template>
    </dl>
    <template v-else-if="action.kind === 'add_stock'">
      <p>{{ action.name }} · {{ action.market }}:{{ action.symbol }}</p>
      <p>自选分组：{{ action.group_name }}</p>
      <dl v-if="holding(action)" class="assistant-action-changes">
        <dt>持仓价</dt><dd>{{ value(action.previous_cost_price) }} → <b>{{ value(action.cost_price) }}</b></dd>
        <dt>持仓数量</dt><dd>{{ value(action.previous_quantity) }} → <b>{{ action.quantity }}</b></dd>
        <dt>涨跌幅</dt><dd :class="dir(action.position?.change_pct)">{{ pct(action.position?.change_pct) }}</dd>
        <dt>持仓金额</dt><dd>{{ money(action.position?.market_value) }}</dd>
        <dt>当天收益</dt><dd :class="dir(action.position?.daily_pnl)">{{ money(action.position?.daily_pnl) }}</dd>
        <dt>当天收益率</dt><dd :class="dir(action.position?.daily_return_pct)">{{ pct(action.position?.daily_return_pct) }}</dd>
        <dt>总收益</dt><dd :class="dir(action.position?.total_pnl)">{{ money(action.position?.total_pnl) }}</dd>
        <dt>总收益率</dt><dd :class="dir(action.position?.total_return_pct)">{{ pct(action.position?.total_return_pct) }}</dd>
      </dl>
      <small v-if="holding(action)">按当前已存行情试算，不含费用。应用后随行情更新。</small>
      <small v-if="holding(action) && action.position?.market_price == null">暂无已存行情，持仓金额和收益会在行情就绪后显示。</small>
      <small v-if="action.already_exists">该股票已在自选中，保留现有分组和置顶设置。</small>
    </template>
    <template v-else-if="action.kind === 'add_alert'">
      <p>{{ action.instrument_name }} · {{ action.instrument_id }}</p>
      <dl class="assistant-action-changes">
        <dt>名称</dt><dd>{{ action.name }}</dd>
        <dt>条件</dt><dd>{{ action.condition_label }}</dd>
        <template v-if="action.threshold != null"><dt>阈值</dt><dd>{{ action.threshold }}</dd></template>
        <template v-if="action.report_id"><dt>来源报告</dt><dd>{{ action.report_id }}</dd></template>
        <dt>冷却</dt><dd>{{ action.cooldown_minutes }} 分钟</dd>
        <dt>有效期</dt><dd>{{ action.expires_label }}</dd>
        <dt>免打扰</dt><dd>{{ action.dnd_start && action.dnd_end ? action.dnd_start + ' – ' + action.dnd_end : '关闭' }}</dd>
        <dt>本规则邮件</dt><dd>{{ action.email ? '开启' : '关闭' }}</dd>
        <dt>规则</dt><dd>{{ action.enabled ? '启用' : '停用' }}</dd>
      </dl>
      <small v-if="action.reference_close != null">涨跌幅将冻结参考收盘 {{ action.reference_close }}。</small>
      <small v-if="action.email">邮件还需本人开启通知，且站点邮箱已配置。未配置时这条提醒仍会发站内通知。</small>
    </template>
    <template v-else-if="action.kind === 'add_journal'">
      <p>{{ action.instrument_name }} · {{ action.instrument_id }}</p>
      <dl class="assistant-action-changes">
        <dt>判断依据</dt><dd>{{ action.rationale }}</dd>
        <template v-if="action.counterargument"><dt>反方观点</dt><dd>{{ action.counterargument }}</dd></template>
        <template v-if="action.invalidation"><dt>失效条件</dt><dd>{{ action.invalidation }}</dd></template>
        <template v-if="action.note"><dt>私人备注</dt><dd>{{ action.note }}</dd></template>
        <template v-if="action.report_id"><dt>来源报告</dt><dd>{{ action.report_id }}</dd></template>
      </dl>
    </template>
    <template v-else-if="action.kind === 'add_topic'">
      <dl class="assistant-action-changes">
        <dt>课题名称</dt><dd>{{ action.name }}</dd>
        <dt>研究问题</dt><dd>{{ action.question || '—' }}</dd>
      </dl>
    </template>
    <template v-else-if="action.kind === 'add_experiment'">
      <p>{{ action.instrument_name }} · {{ action.parameters.instrument_id }}</p>
      <dl class="assistant-action-changes">
        <dt>课题</dt><dd>{{ action.topic_name }}</dd>
        <dt>初始资金</dt><dd>{{ money(action.parameters.initial_cash) }}</dd>
        <dt>快线 / 慢线</dt><dd>{{ action.parameters.fast }} / {{ action.parameters.slow }}</dd>
        <dt>样本内占比</dt><dd>{{ pct(action.parameters.train_ratio * 100) }}</dd>
        <dt>止损</dt><dd>{{ pct(action.parameters.stop_loss_pct * 100) }}</dd>
        <dt>严格核验</dt><dd>{{ action.parameters.strict ? '开启' : '关闭' }}</dd>
        <template v-if="action.index_id"><dt>指数基准</dt><dd>{{ action.index_id }}</dd></template>
        <template v-if="action.parameters.start_date || action.parameters.end_date"><dt>日期</dt><dd>{{ action.parameters.start_date || '不限' }} – {{ action.parameters.end_date || '不限' }}</dd></template>
      </dl>
      <small>应用后进入实验队列，和其他研究任务共用等待名额。</small>
    </template>
    <p v-if="action.changes?.some((c: any) => c.field === 'automatic_ai' && c.after)" class="warning-text">开启后，已启用的研究计划可能消耗个人模型额度。</p>
    <small v-if="action.applied_at" role="status">已由你手动应用</small>
    <template v-else>
      <small>方案尚未执行。核对后点击按钮应用。</small>
      <button class="secondary small" type="button" :disabled="disabled || (action.already_exists && !holding(action))" @click="$emit('apply')">{{ applyLabel(action) }}</button>
    </template>
  </section>
</template>

<style scoped>
.assistant-action{margin:10px 0;padding:13px 14px;border:1px solid var(--border);border-radius:8px;background:var(--surface-soft);color:var(--dark);font-size:12px;line-height:1.7;overflow-wrap:anywhere}
.assistant-action.is-applied{border-color:color-mix(in srgb,var(--success) 26%,var(--border))}
.assistant-action-head{display:flex;align-items:center;justify-content:space-between;gap:10px;margin-bottom:4px}
.assistant-action-head>strong{font-size:13px;font-weight:600;color:var(--dark)}
.assistant-action p{margin:6px 0;color:var(--dark)}
.assistant-action small{display:block;color:var(--muted);margin:6px 0}
.assistant-action button{margin-top:8px}
.assistant-action-changes{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr);gap:6px 12px;margin:10px 0;padding:9px 11px;border:1px solid var(--border);border-radius:6px;background:var(--surface)}
.assistant-action-changes dt{color:var(--muted)}
.assistant-action-changes dd{margin:0;color:var(--dark);font-variant-numeric:tabular-nums}
.assistant-action-changes dd b{color:var(--accent-text);font-weight:600}
</style>
