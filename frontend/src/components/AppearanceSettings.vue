<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Check, Monitor, Moon, Palette, RotateCcw, Sun } from 'lucide-vue-next'
import {
  accentPresets,
  appearance,
  appearanceSaved,
  contrastRatio,
  displayPreferences,
  resetAppearance,
  resolvedTheme,
  surfacePresets,
  updateAppearance,
  updateDisplay,
  type ThemeMode,
} from '../appearance'

const themes = [
  { id: 'light' as ThemeMode, name: '浅色', description: '适合日间高对比度阅读', icon: Sun },
  { id: 'dark' as ThemeMode, name: '深色', description: '适合夜间与长时间盯盘', icon: Moon },
  { id: 'system' as ThemeMode, name: '跟随系统', description: '随设备外观自动切换', icon: Monitor },
]
const densities = [
  { id: 'comfortable' as const, name: '标准', note: '留白均衡，适合日常研读' },
  { id: 'compact' as const, name: '紧凑终端', note: '收紧表格与卡片行距，同屏容纳更多证券' },
]
const colorInput = ref(appearance.accent), invalidColor = ref(false)
watch(() => appearance.accent, value => { colorInput.value = value; invalidColor.value = false })
const colorName = computed(() => accentPresets.find(preset => preset.color === appearance.accent)?.name || '自定义')
const currentSurface = computed(() => surfacePresets.find(item => item.id === displayPreferences.surface) || surfacePresets[0]!)
const previewVars = computed(() => ({
  '--pv-l-bg': currentSurface.value.light.background,
  '--pv-l-sf': currentSurface.value.light.surface,
  '--pv-l-bd': currentSurface.value.light.border,
  '--pv-l-tx': currentSurface.value.light.muted,
  '--pv-d-bg': currentSurface.value.dark.background,
  '--pv-d-sf': currentSurface.value.dark.surface,
  '--pv-d-bd': currentSurface.value.dark.border,
  '--pv-d-tx': currentSurface.value.dark.muted,
}))
function swatchCheckColor(hex: string) {
  return contrastRatio(hex, '#ffffff') >= 4.5 ? '#ffffff' : '#111111'
}
function setCustomColor() {
  const value = colorInput.value.trim()
  invalidColor.value = !/^#[\da-f]{6}$/i.test(value)
  if (!invalidColor.value) { updateAppearance({ accent: value }); colorInput.value = appearance.accent }
}
function reset() { resetAppearance(); colorInput.value = appearance.accent; invalidColor.value = false }
</script>

<template>
  <section class="panel appearance-settings" aria-labelledby="appearance-title" :style="previewVars">
    <div class="panel-heading">
      <div><h2 id="appearance-title"><Palette :size="19" />主题与显示</h2><p>调整明暗模式、界面底色、强调色、行情涨跌色与信息密度，即时生效并保存在本机。</p></div>
      <button type="button" class="text-button appearance-reset" @click="reset"><RotateCcw :size="14" />恢复默认</button>
    </div>
    <div class="appearance-body">
      <fieldset class="appearance-fieldset">
        <legend>界面主题<span>当前为{{ resolvedTheme === 'dark' ? '深色' : '浅色' }}</span></legend>
        <div class="appearance-themes">
          <label v-for="theme in themes" :key="theme.id" class="appearance-theme" :class="{ selected: appearance.theme === theme.id }">
            <input type="radio" name="appearance-theme" :value="theme.id" :checked="appearance.theme === theme.id" @change="updateAppearance({ theme: theme.id })" />
            <span class="appearance-theme-preview" :class="'preview-' + theme.id" aria-hidden="true"><i /><span><b /><b /><b /></span></span>
            <span class="appearance-theme-name"><component :is="theme.icon" :size="16" /><strong>{{ theme.name }}</strong><Check v-if="appearance.theme === theme.id" :size="15" /></span>
            <small>{{ theme.description }}</small>
          </label>
        </div>
      </fieldset>

      <fieldset class="appearance-fieldset appearance-section">
        <legend>界面底色<span>{{ currentSurface.name }}</span></legend>
        <div class="appearance-surfaces">
          <label v-for="item in surfacePresets" :key="item.id" class="appearance-surface" :class="{ selected: displayPreferences.surface === item.id }">
            <input type="radio" name="appearance-surface" :value="item.id" :checked="displayPreferences.surface === item.id" @change="updateDisplay({ surface: item.id })" />
            <span class="surface-chip" aria-hidden="true">
              <i :style="{ background: item.light.background, borderColor: item.light.border }"><b :style="{ background: item.light.surface }" /></i>
              <i :style="{ background: item.dark.background, borderColor: item.dark.border }"><b :style="{ background: item.dark.surface }" /></i>
            </span>
            <span class="surface-copy">
              <strong>{{ item.name }}<Check v-if="displayPreferences.surface === item.id" :size="14" /></strong>
              <small>{{ item.description }}</small>
            </span>
          </label>
        </div>
      </fieldset>

      <div class="appearance-color-layout">
        <div class="appearance-controls-col">
          <fieldset class="appearance-fieldset">
            <legend>强调色<span>{{ colorName }}</span></legend>
            <div class="appearance-swatches">
              <label v-for="preset in accentPresets" :key="preset.color" class="appearance-swatch" :class="{ selected: appearance.accent === preset.color }" :title="preset.name">
                <input type="radio" name="appearance-accent" :value="preset.color" :checked="appearance.accent === preset.color" :aria-label="preset.name" @change="updateAppearance({ accent: preset.color })" />
                <span :style="{ background: preset.color, color: swatchCheckColor(preset.color) }"><Check v-if="appearance.accent === preset.color" :size="16" /></span>
              </label>
            </div>
          </fieldset>
          <div class="appearance-custom">
            <label class="appearance-picker">自定义<input type="color" :value="appearance.accent" aria-label="选择自定义主题色" @input="updateAppearance({ accent: ($event.target as HTMLInputElement).value })" /></label>
            <input v-model="colorInput" class="appearance-hex" aria-label="主题色十六进制值" :aria-invalid="invalidColor" :aria-describedby="invalidColor ? 'appearance-color-error' : undefined" maxlength="7" placeholder="#1b674c" spellcheck="false" @blur="setCustomColor" @keydown.enter.prevent="setCustomColor" />
          </div>
          <p v-if="invalidColor" id="appearance-color-error" class="appearance-error" role="alert">请输入 # 开头的六位十六进制颜色，如 #2563eb。</p>

          <fieldset class="appearance-fieldset appearance-market">
            <legend>行情涨跌色</legend>
            <div class="appearance-radio-pills">
              <label :class="{ selected: appearance.marketColors === 'red-up' }"><input type="radio" name="appearance-market" value="red-up" :checked="appearance.marketColors === 'red-up'" @change="updateAppearance({ marketColors: 'red-up' })" />红涨绿跌</label>
              <label :class="{ selected: appearance.marketColors === 'green-up' }"><input type="radio" name="appearance-market" value="green-up" :checked="appearance.marketColors === 'green-up'" @change="updateAppearance({ marketColors: 'green-up' })" />绿涨红跌</label>
            </div>
            <small>同步应用于行情数值、收益与 K 线及 MACD 柱状图。</small>
          </fieldset>

          <fieldset class="appearance-fieldset appearance-market">
            <legend>界面密度</legend>
            <div class="appearance-radio-pills">
              <label v-for="d in densities" :key="d.id" :class="{ selected: displayPreferences.density === d.id }"><input type="radio" name="appearance-density" :value="d.id" :checked="displayPreferences.density === d.id" @change="updateDisplay({ density: d.id })" />{{ d.name }}</label>
            </div>
            <small>{{ densities.find(d => d.id === displayPreferences.density)?.note }}</small>
          </fieldset>
        </div>

        <div class="appearance-live-preview" :class="{ 'is-compact-preview': displayPreferences.density === 'compact' }" aria-label="当前外观预览">
          <div class="appearance-preview-heading">
            <span>终端预览</span>
            <span class="appearance-preview-tags">
              <span class="tag">{{ currentSurface.name }}</span>
              <span class="tag">{{ colorName }}</span>
            </span>
          </div>
          <div class="appearance-mini-table">
            <div class="appearance-mini-row">
              <div><strong>上涨示例</strong><small>SH:510300</small></div>
              <span class="tag green">已核验</span>
              <b class="up">+2.36%</b>
            </div>
            <div class="appearance-mini-row">
              <div><strong>下跌示例</strong><small>SZ:159915</small></div>
              <span class="tag amber">待核验</span>
              <b class="down">−1.28%</b>
            </div>
          </div>
          <div class="appearance-sample-actions">
            <span class="appearance-sample-button"><Check :size="14" />主要操作</span>
            <span class="appearance-sample-secondary">次要按钮</span>
          </div>
          <small>示例数值仅用于主题、涨跌色与密度预览</small>
        </div>
      </div>

      <p class="appearance-save-status" :class="{ 'appearance-error': !appearanceSaved }" role="status">{{ appearanceSaved ? '外观与显示设置已在本机保存' : '当前环境无法保存外观设置；本次选择仍已生效，关闭后可能恢复默认。' }}</p>
    </div>
  </section>
</template>

<style scoped>
.appearance-settings { margin-bottom: 24px; }
.appearance-settings h2 { display: flex; align-items: center; gap: 9px; }
.appearance-settings h2 svg { color: var(--accent-text); }
.appearance-settings .panel-heading { flex-wrap: wrap; }
.appearance-body { padding: 0 24px 22px; }
.appearance-fieldset { min-width: 0; margin: 0; padding: 0; border: 0; }
.appearance-section { margin-top: 22px; padding-top: 20px; border-top: 1px solid var(--border); }
.appearance-fieldset legend { width: 100%; margin-bottom: 13px; padding: 0; font-size: 13px; font-weight: 600; color: var(--dark); }
.appearance-fieldset legend > span { margin-left: 10px; color: var(--muted); font-size: 12px; font-weight: 400; }
.appearance-themes { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
.appearance-theme { position: relative; display: block; padding: 11px; border: 1px solid var(--border); border-radius: 8px; cursor: pointer; background: var(--surface); transition: border-color .14s ease, background-color .14s ease; }
.appearance-theme:hover { border-color: var(--border-hover, var(--muted)); }
.appearance-theme.selected { border-color: var(--accent-text); box-shadow: 0 0 0 1px var(--accent-text); }
.appearance-theme > input, .appearance-surface > input, .appearance-swatch > input, .appearance-radio-pills input { position: absolute; width: 1px; height: 1px; min-height: 0; opacity: 0; }
.appearance-theme:focus-within, .appearance-surface:focus-within, .appearance-swatch:focus-within, .appearance-radio-pills label:focus-within { outline: 2px solid var(--accent-text); outline-offset: 2px; }
.appearance-theme-preview { display: flex; height: 74px; gap: 9px; border: 1px solid var(--pv-l-bd); border-radius: 5px; overflow: hidden; background: var(--pv-l-bg); }
.appearance-theme-preview > i { width: 24%; background: var(--pv-l-sf); border-right: 1px solid var(--pv-l-bd); }
.appearance-theme-preview > span { flex: 1; display: grid; gap: 6px; padding: 10px 10px 10px 0; }
.appearance-theme-preview b { height: 7px; width: 55%; border-radius: 2px; background: color-mix(in srgb, var(--pv-l-tx) 32%, transparent); }
.appearance-theme-preview b:first-child { width: 36%; background: var(--accent); }
.appearance-theme-preview b:last-child { height: 22px; width: 100%; background: var(--pv-l-sf); border: 1px solid var(--pv-l-bd); border-radius: 3px; }
.preview-dark { background: var(--pv-d-bg); border-color: var(--pv-d-bd); }
.preview-dark > i { background: var(--pv-d-sf); border-color: var(--pv-d-bd); }
.preview-dark b { background: color-mix(in srgb, var(--pv-d-tx) 36%, transparent); }
.preview-dark b:last-child { background: var(--pv-d-sf); border-color: var(--pv-d-bd); }
.preview-system { background: linear-gradient(112deg, var(--pv-l-bg) 50%, var(--pv-d-bg) 50%); border-color: var(--border); }
.preview-system > i { background: var(--pv-l-sf); border-color: var(--pv-l-bd); }
.preview-system b:last-child { background: linear-gradient(112deg, var(--pv-l-sf) 45%, var(--pv-d-sf) 45%); border-color: var(--border); }
.appearance-theme-name { display: flex; align-items: center; gap: 7px; margin: 10px 0 3px; color: var(--dark); font-size: 13px; }
.appearance-theme-name > svg:last-child:not(:first-child) { margin-left: auto; color: var(--accent-text); }
.appearance-theme > small { display: block; color: var(--muted); font-size: 11.5px; }

.appearance-surfaces { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px; }
.appearance-surface { position: relative; display: flex; align-items: center; gap: 10px; padding: 10px 11px; border: 1px solid var(--border); border-radius: 8px; background: var(--surface); cursor: pointer; transition: border-color .14s ease, background-color .14s ease; }
.appearance-surface:hover { border-color: var(--border-hover, var(--muted)); background: var(--surface-hover, var(--surface-soft)); }
.appearance-surface.selected { border-color: var(--accent-text); box-shadow: 0 0 0 1px var(--accent-text); }
.surface-chip { display: grid; grid-template-columns: 1fr 1fr; width: 34px; height: 28px; flex-shrink: 0; border-radius: 5px; overflow: hidden; border: 1px solid var(--border); }
.surface-chip > i { display: flex; align-items: flex-end; justify-content: flex-end; padding: 3px; }
.surface-chip > i:first-child { border-right: 1px solid var(--border); }
.surface-chip > i > b { display: block; width: 8px; height: 10px; border-radius: 1.5px; }
.surface-copy { min-width: 0; flex: 1; }
.surface-copy strong { display: flex; align-items: center; justify-content: space-between; gap: 4px; color: var(--dark); font-size: 12.5px; font-weight: 600; }
.surface-copy strong svg { color: var(--accent-text); flex-shrink: 0; }
.surface-copy small { display: block; margin-top: 2px; color: var(--muted); font-size: 11px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }

.appearance-color-layout { display: grid; grid-template-columns: 1.25fr 1fr; gap: 24px; margin-top: 22px; padding-top: 20px; border-top: 1px solid var(--border); align-items: start; }
.appearance-swatches { display: flex; flex-wrap: wrap; gap: 8px; }
.appearance-swatch { display: block; position: relative; padding: 3px; border: 1.5px solid transparent; border-radius: 50%; cursor: pointer; transition: border-color .14s ease; }
.appearance-swatch:hover { border-color: color-mix(in srgb, var(--muted) 50%, transparent); }
.appearance-swatch.selected { border-color: var(--accent-text); }
.appearance-swatch > span { display: grid; place-items: center; width: 28px; height: 28px; border-radius: 50%; }
.appearance-custom { display: flex; align-items: center; gap: 10px; margin-top: 14px; }
.appearance-picker { display: flex; align-items: center; gap: 8px; color: var(--muted); font-size: 12px; }
.appearance-picker input { width: 34px; height: 32px; min-height: 32px; padding: 3px; border: 1px solid var(--border); border-radius: 6px; background: var(--surface); cursor: pointer; }
.appearance-hex { width: 106px; height: 32px; min-height: 32px; padding: 4px 10px; border: 1px solid var(--border); border-radius: 6px; background: var(--surface); font-family: var(--font-mono, ui-monospace, Consolas, monospace); font-size: 12.5px; }
.appearance-hex[aria-invalid=true] { border-color: var(--danger); }
.appearance-error { color: var(--danger); font-size: 12px; margin: 8px 0 0; }
.appearance-market { margin-top: 18px; }
.appearance-market legend { margin-bottom: 9px; }
.appearance-radio-pills { display: inline-flex; padding: 2px; border: 1px solid var(--border); border-radius: 6px; background: var(--surface-soft); gap: 2px; }
.appearance-radio-pills label { position: relative; display: inline-flex; align-items: center; justify-content: center; min-height: 30px; padding: 4px 12px; border: 1px solid transparent; border-radius: 4px; color: var(--muted); font-size: 12.5px; font-weight: 500; cursor: pointer; transition: background-color .12s ease, color .12s ease; }
.appearance-radio-pills label:hover { color: var(--dark); }
.appearance-radio-pills label.selected { background: var(--surface); border-color: var(--border); color: var(--dark); font-weight: 600; }
.appearance-market small { display: block; margin-top: 7px; color: var(--muted); font-size: 11.5px; }

.appearance-live-preview { padding: 16px 18px; border: 1px solid var(--border); border-radius: 8px; background: var(--surface-soft); }
.appearance-preview-heading { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 12px; font-size: 12px; color: var(--muted); }
.appearance-preview-tags { display: inline-flex; gap: 6px; }
.appearance-mini-table { border: 1px solid var(--border); border-radius: 6px; background: var(--surface); overflow: hidden; }
.appearance-mini-row { display: grid; grid-template-columns: minmax(0, 1fr) auto auto; align-items: center; gap: 10px; padding: 11px 13px; border-bottom: 1px solid var(--border-subtle, var(--border)); font-variant-numeric: tabular-nums; }
.appearance-mini-row:last-child { border-bottom: 0; }
.appearance-mini-row strong { display: block; font-size: 13px; font-weight: 600; color: var(--dark); }
.appearance-mini-row small { display: block; margin-top: 2px; font-size: 11px; color: var(--muted); }
.appearance-mini-row b { font-size: 14px; font-weight: 600; }
.is-compact-preview .appearance-mini-row { padding: 7px 11px; }
.is-compact-preview .appearance-mini-row strong { font-size: 12.5px; }
.is-compact-preview .appearance-mini-row b { font-size: 13px; }
.appearance-sample-actions { display: flex; align-items: center; gap: 8px; margin-top: 14px; }
.appearance-sample-button { display: inline-flex; align-items: center; gap: 6px; padding: 7px 12px; border-radius: 6px; background: var(--accent); color: var(--on-accent); font-size: 12px; font-weight: 600; }
.appearance-sample-secondary { display: inline-flex; align-items: center; padding: 7px 12px; border: 1px solid var(--border); border-radius: 6px; background: var(--surface); color: var(--dark); font-size: 12px; font-weight: 500; }
.appearance-live-preview > small { display: block; margin-top: 11px; font-size: 11px; color: var(--muted); }
.appearance-save-status { margin: 20px 0 0; font-size: 12px; color: var(--muted); }
.appearance-save-status.appearance-error { color: var(--danger); }

@media (max-width: 960px) {
  .appearance-surfaces { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@media (max-width: 700px) {
  .appearance-body { padding: 0 16px 18px; }
  .appearance-themes { gap: 8px; }
  .appearance-theme { padding: 9px; }
  .appearance-theme-preview { height: 56px; }
  .appearance-theme > small { display: none; }
  .appearance-theme-name { gap: 5px; font-size: 12px; flex-wrap: wrap; }
  .appearance-surfaces { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
  .appearance-color-layout { grid-template-columns: 1fr; gap: 20px; }
  .appearance-live-preview { padding: 14px; }
  .appearance-swatches { gap: 8px; }
}
</style>
