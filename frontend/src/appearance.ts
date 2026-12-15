import { computed, reactive, readonly, ref } from 'vue'

export type ThemeMode = 'system' | 'light' | 'dark'
export type MarketColors = 'red-up' | 'green-up'
export type SurfacePreset = 'classic' | 'paper' | 'slate' | 'sepia'
export type UiDensity = 'comfortable' | 'compact'
export interface AppearanceSettings {
  theme: ThemeMode
  accent: string
  marketColors: MarketColors
}
export interface DisplayPreferences {
  surface: SurfacePreset
  density: UiDensity
}

export const APPEARANCE_KEY = 'stockai.appearance.v1'
export const APPEARANCE_DISPLAY_KEY = 'stockai.appearance.display.v1'
export const DEFAULT_APPEARANCE: AppearanceSettings = { theme: 'system', accent: '#1b674c', marketColors: 'red-up' }
export const DEFAULT_DISPLAY: DisplayPreferences = { surface: 'classic', density: 'comfortable' }
export const accentPresets = [
  { name: '森林绿', color: '#1b674c' },
  { name: '湖水蓝', color: '#2563eb' },
  { name: '墨蓝', color: '#1e40af' },
  { name: '青碧', color: '#0f766e' },
  { name: '鸢尾紫', color: '#7c3aed' },
  { name: '琥珀', color: '#b45309' },
  { name: '玫瑰', color: '#be185d' },
  { name: '石墨', color: '#334155' },
]
export const surfacePresets: {
  id: SurfacePreset
  name: string
  description: string
  light: { background: string, surface: string, surfaceSoft: string, text: string, muted: string, border: string }
  dark: { background: string, surface: string, surfaceSoft: string, text: string, muted: string, border: string }
}[] = [
  {
    id: 'classic',
    name: '经典纸墨',
    description: '暖灰画布与深松暗夜',
    light: { background: '#f5f4f0', surface: '#ffffff', surfaceSoft: '#f7f7f3', text: '#1c2b26', muted: '#5f6f68', border: '#e3ebe6' },
    dark: { background: '#101816', surface: '#18211e', surfaceSoft: '#212b27', text: '#e6f0ea', muted: '#a3b5ab', border: '#31423b' },
  },
  {
    id: 'paper',
    name: '极简纯白',
    description: '中性白纸与曜石炭黑',
    light: { background: '#f5f6f8', surface: '#ffffff', surfaceSoft: '#f2f4f7', text: '#181d22', muted: '#5f6975', border: '#e1e5ea' },
    dark: { background: '#111316', surface: '#181b20', surfaceSoft: '#21252c', text: '#ebedf0', muted: '#9aa3b0', border: '#2e343e' },
  },
  {
    id: 'slate',
    name: '金融石板',
    description: '冷静灰蓝与深夜终端',
    light: { background: '#eef2f6', surface: '#ffffff', surfaceSoft: '#f4f7fa', text: '#162231', muted: '#57687c', border: '#d9e2ec' },
    dark: { background: '#0e141f', surface: '#151d2b', surfaceSoft: '#1d2738', text: '#e6edf7', muted: '#95a5bc', border: '#2b394f' },
  },
  {
    id: 'sepia',
    name: '暖宣护眼',
    description: '柔光宣纸与深褐护眼',
    light: { background: '#f2ede3', surface: '#fbf9f4', surfaceSoft: '#eee8db', text: '#2b241b', muted: '#6b6052', border: '#e1d8c7' },
    dark: { background: '#191612', surface: '#221e19', surfaceSoft: '#2c2721', text: '#efe8dc', muted: '#afa494', border: '#3e372e' },
  },
]

export function normalizeAppearance(value: unknown): AppearanceSettings {
  const input = value && typeof value === 'object' ? value as Partial<AppearanceSettings> : {}
  return {
    theme: ['system', 'light', 'dark'].includes(input.theme as string) ? input.theme! : DEFAULT_APPEARANCE.theme,
    accent: typeof input.accent === 'string' && /^#[\da-f]{6}$/i.test(input.accent) ? input.accent.toLowerCase() : DEFAULT_APPEARANCE.accent,
    marketColors: input.marketColors === 'green-up' ? 'green-up' : 'red-up',
  }
}

export function normalizeDisplay(value: unknown): DisplayPreferences {
  const input = value && typeof value === 'object' ? value as Partial<DisplayPreferences> : {}
  const surface = surfacePresets.some(item => item.id === input.surface) ? input.surface! : DEFAULT_DISPLAY.surface
  const density = input.density === 'compact' ? 'compact' : 'comfortable'
  return { surface, density }
}

function parseAppearance(raw: string | null) {
  try { return normalizeAppearance(raw ? JSON.parse(raw) : null) }
  catch { return { ...DEFAULT_APPEARANCE } }
}

function parseDisplay(raw: string | null) {
  try { return normalizeDisplay(raw ? JSON.parse(raw) : null) }
  catch { return { ...DEFAULT_DISPLAY } }
}

function rgb(hex: string) { return [1, 3, 5].map(index => parseInt(hex.slice(index, index + 2), 16)) }
export function mixColor(color: string, target: string, weight: number) {
  const end = rgb(target)
  return '#' + rgb(color).map((value, index) => Math.round(value * (1 - weight) + end[index]! * weight).toString(16).padStart(2, '0')).join('')
}
function luminance(color: string) {
  const channels = rgb(color).map(value => {
    const channel = value / 255
    return channel <= .04045 ? channel / 12.92 : ((channel + .055) / 1.055) ** 2.4
  })
  return channels[0]! * .2126 + channels[1]! * .7152 + channels[2]! * .0722
}
export function contrastRatio(first: string, second: string) {
  const values = [luminance(first), luminance(second)].sort((a, b) => b - a)
  return (values[0]! + .05) / (values[1]! + .05)
}
function readableAccent(accent: string, surface: string, dark: boolean) {
  for (let step = 0; step <= 20; step++) {
    const candidate = mixColor(accent, dark ? '#ffffff' : '#000000', step / 20)
    if (contrastRatio(candidate, surface) >= 4.5) return candidate
  }
  return dark ? '#ffffff' : '#000000'
}

// CSS 和画布共用一套颜色，切换主题、底色风格或密度时无需重新加载行情。
export function buildAppearancePalette(settings: AppearanceSettings, dark: boolean, surfacePreset: SurfacePreset = 'classic') {
  const preset = surfacePresets.find(item => item.id === surfacePreset) || surfacePresets[0]!
  const scheme = dark ? preset.dark : preset.light
  const { background, surface, surfaceSoft, text, muted, border } = scheme
  const red = dark ? '#ff858d' : '#bf3545'
  const green = dark ? '#61d6a5' : '#08794f'
  const accentText = readableAccent(settings.accent, surfaceSoft, dark)
  const onAccent = contrastRatio(settings.accent, '#ffffff') >= 4.5 ? '#ffffff' : '#000000'
  return {
    background, surface, surfaceSoft, text, muted, border,
    accent: settings.accent,
    accentHover: mixColor(settings.accent, onAccent === '#ffffff' ? '#000000' : '#ffffff', .18),
    accentText,
    accentSoft: mixColor(settings.accent, surface, dark ? .85 : .93),
    onAccent,
    up: settings.marketColors === 'red-up' ? red : green,
    down: settings.marketColors === 'red-up' ? green : red,
    ma5: dark ? '#e5b95c' : '#c48f2c',
    ma20: dark ? '#6aa4ef' : '#3b72be',
    ma60: dark ? '#b48fe0' : '#8461b0',
    dif: dark ? '#e5b95c' : '#c48f2c',
    dea: dark ? '#6aa4ef' : '#3b72be',
    benchmarkHold: dark ? '#d9b46c' : '#b28638',
    benchmarkIndex: dark ? '#9ea6d4' : '#6c74a8',
  }
}

const state = reactive<AppearanceSettings>({ ...DEFAULT_APPEARANCE })
const displayState = reactive<DisplayPreferences>({ ...DEFAULT_DISPLAY })
const systemDark = ref(false)
export const appearance = readonly(state)
export const displayPreferences = readonly(displayState)
export const appearanceSaved = ref(true)
export const resolvedTheme = computed(() => state.theme === 'system' ? (systemDark.value ? 'dark' : 'light') : state.theme)
export const appearancePalette = computed(() => buildAppearancePalette(state, resolvedTheme.value === 'dark', displayState.surface))
let initialized = false

function applyAppearance() {
  const root = document.documentElement, palette = appearancePalette.value
  root.dataset.theme = resolvedTheme.value
  root.dataset.marketColors = state.marketColors
  root.dataset.surface = displayState.surface
  root.dataset.density = displayState.density
  const tokens: Record<string, string> = {
    '--canvas': palette.background, '--surface': palette.surface, '--surface-soft': palette.surfaceSoft,
    '--text-primary': palette.text, '--text-muted': palette.muted, '--line': palette.border,
    '--accent': palette.accent, '--accent-hover': palette.accentHover, '--accent-text': palette.accentText,
    '--accent-soft': palette.accentSoft, '--on-accent': palette.onAccent,
    '--green': palette.accent, '--green-dark': palette.accentHover, '--dark': palette.text,
    '--muted': palette.muted, '--border': palette.border, '--quote-up': palette.up, '--quote-down': palette.down,
  }
  for (const [name, value] of Object.entries(tokens)) root.style.setProperty(name, value)
  document.querySelector('meta[name="theme-color"]')?.setAttribute('content', palette.background)
}

// 在挂载应用前恢复本机外观；系统和其他窗口的更改也会即时应用。
export function initializeAppearance() {
  if (initialized) return
  initialized = true
  try {
    Object.assign(state, parseAppearance(window.localStorage.getItem(APPEARANCE_KEY)))
    Object.assign(displayState, parseDisplay(window.localStorage.getItem(APPEARANCE_DISPLAY_KEY)))
  }
  catch { appearanceSaved.value = false }
  const media = window.matchMedia('(prefers-color-scheme: dark)')
  systemDark.value = media.matches
  media.addEventListener('change', event => {
    systemDark.value = event.matches
    if (state.theme === 'system') applyAppearance()
  })
  window.addEventListener('storage', event => {
    if (event.key !== APPEARANCE_KEY && event.key !== APPEARANCE_DISPLAY_KEY && event.key !== null) return
    if (event.key === APPEARANCE_KEY || event.key === null) Object.assign(state, parseAppearance(event.newValue))
    if (event.key === APPEARANCE_DISPLAY_KEY || event.key === null) Object.assign(displayState, parseDisplay(event.newValue))
    appearanceSaved.value = true
    applyAppearance()
  })
  applyAppearance()
}

export function updateAppearance(patch: Partial<AppearanceSettings>) {
  Object.assign(state, normalizeAppearance({ ...state, ...patch }))
  applyAppearance()
  try {
    window.localStorage.setItem(APPEARANCE_KEY, JSON.stringify(state))
    appearanceSaved.value = true
  } catch { appearanceSaved.value = false }
}

export function updateDisplay(patch: Partial<DisplayPreferences>) {
  Object.assign(displayState, normalizeDisplay({ ...displayState, ...patch }))
  applyAppearance()
  try {
    window.localStorage.setItem(APPEARANCE_DISPLAY_KEY, JSON.stringify(displayState))
    appearanceSaved.value = true
  } catch { appearanceSaved.value = false }
}

export function resetAppearance() {
  updateAppearance(DEFAULT_APPEARANCE)
  updateDisplay(DEFAULT_DISPLAY)
}
