<script setup lang="ts">
// 按需绘制不复权价格与指标图或模拟权益曲线，并管理图表尺寸和销毁。
import { computed, onMounted, onBeforeUnmount, ref, watch, nextTick } from 'vue'
import { ChartCandlestick } from 'lucide-vue-next'
import * as echarts from 'echarts/core'
import { CandlestickChart, LineChart, BarChart } from 'echarts/charts'
import { GridComponent, TooltipComponent, DataZoomComponent, LegendComponent, MarkLineComponent } from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'
import { appearancePalette, mixColor } from '../appearance'
echarts.use([CandlestickChart, LineChart, BarChart, GridComponent, TooltipComponent, DataZoomComponent, LegendComponent, MarkLineComponent, CanvasRenderer])
// 统一接收 K 线、技术指标、支撑阻力参考与权益数据，并为缺失序列提供空列表。
const props = withDefaults(defineProps<{ bars?: any[], indicators?: any[], curve?: any[], kind?: string, indicator?: string, support?: number | null, resistance?: number | null }>(), { bars: () => [], indicators: () => [], curve: () => [], kind: 'candle', indicator: 'volume', support: null, resistance: null })
const root = ref<HTMLElement>(); let chart: echarts.ECharts | undefined; let observer: ResizeObserver | undefined
// 将成交量等大数值转换为中文万、亿单位。
const compact = (v: number) => Math.abs(v) >= 1e8 ? (v / 1e8).toFixed(1) + '亿' : Math.abs(v) >= 1e4 ? (v / 1e4).toFixed(0) + '万' : String(v)
// 按图表类型判断是否存在可绘制的数据。
const hasData = computed(() => props.kind === 'equity' ? props.curve.length > 0 : props.bars.length > 0)
// 复用图表实例，按权益或 K 线模式生成配置，缺少数据时清空画布。
function draw() {
  if (!root.value || !hasData.value) { chart?.clear(); return }
  chart ||= echarts.init(root.value)
  const palette = appearancePalette.value
  const pointerColor = mixColor(palette.muted, palette.border, .3)
  const common = {
    animation: false,
    textStyle: { fontFamily: '-apple-system, BlinkMacSystemFont, "Segoe UI Variable Text", "PingFang SC", "Microsoft YaHei UI", sans-serif', color: palette.muted, fontSize: 11 },
    tooltip: {
      trigger: 'axis' as const,
      backgroundColor: palette.surface,
      borderColor: palette.border,
      borderWidth: 1,
      padding: [8, 12],
      textStyle: { color: palette.text, fontSize: 12 },
      axisPointer: { type: 'cross' as const, lineStyle: { color: pointerColor, type: 'dashed' as const, width: 1 }, crossStyle: { color: pointerColor, width: 1 }, label: { backgroundColor: palette.surfaceSoft, color: palette.text, borderColor: palette.border, borderWidth: 1 } },
      extraCssText: 'border-radius: 6px; box-shadow: 0 4px 16px rgba(0,0,0,0.08);',
    },
  }
  // 权益曲线按归档估值绘制，横轴使用各点原始时间。
  if (props.kind === 'equity') {
    chart.setOption({ ...common, grid: { left: 65, right: 24, top: 28, bottom: 36 }, xAxis: { type: 'category', data: props.curve.map(x => x.ts.slice(0, 10)), axisLine: { lineStyle: { color: palette.border } }, axisTick: { show: false }, axisLabel: { color: palette.muted } }, yAxis: { type: 'value', scale: true, axisLabel: { color: palette.muted }, splitLine: { lineStyle: { color: palette.border, type: 'dashed', opacity: .7 } } }, series: [{ type: 'line', data: props.curve.map(x => x.equity===null||x.equity===undefined||!Number.isFinite(Number(x.equity))?null:Number(x.equity)), connectNulls: false, showSymbol: false, lineStyle: { color: palette.accentText, width: 1.8 }, areaStyle: { color: mixColor(palette.accent, palette.surface, .92) } }] }, true)
    return
  }
  const dates = props.bars.map(x => x.ts.slice(0, 16).replace('T', ' '))
  // 总览仅绘制实际收盘价与成交量；细节页继续使用完整 K 线。
  if (props.kind === 'trend') {
    // 缺失或非数字留空，不把空值画成 0。
    const validNumber = (value: unknown) => value === null || value === undefined || value === '' || !Number.isFinite(Number(value)) ? null : Number(value)
    chart.setOption({
      ...common,
      grid: [{ left: 58, right: 24, top: 14, height: '64%' }, { left: 58, right: 24, top: '78%', height: '11%' }],
      axisPointer: { link: [{ xAxisIndex: 'all' }] },
      // 日期只标在下方成交量轴，价格轴不再重复。
      xAxis: [0, 1].map(index => ({ type: 'category', gridIndex: index, data: dates, boundaryGap: false, axisLine: { show: false }, axisTick: { show: false }, axisLabel: { show: index === 1, color: palette.muted, fontSize: 10, hideOverlap: true, formatter: (value: string) => value.slice(5, 10).replace('-', '/') } })),
      yAxis: [{ scale: true, splitNumber: 3, axisLabel: { color: palette.muted, fontSize: 10 }, splitLine: { lineStyle: { color: palette.border, type: 'dashed', opacity: .6 } } }, { gridIndex: 1, show: false, min: 0 }],
      series: [
        // 不复权收盘按真实折线绘制，不做平滑插值；空缺处保持断开。
        { name: '不复权收盘', type: 'line', data: props.bars.map(bar => validNumber(bar.close)), showSymbol: props.bars.length === 1, symbol: 'circle', symbolSize: 5, connectNulls: false, lineStyle: { color: palette.accentText, width: 1.8 }, itemStyle: { color: palette.accentText }, areaStyle: { color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [{ offset: 0, color: mixColor(palette.accent, palette.surface, .84) }, { offset: 1, color: palette.surface }]) } },
        // 成交量放在下方副图，与价格共用时间轴。
        { name: '成交量', type: 'bar', xAxisIndex: 1, yAxisIndex: 1, data: props.bars.map(bar => validNumber(bar.volume)), barMaxWidth: 6, itemStyle: { color: mixColor(palette.muted, palette.surface, .58) } },
      ],
    }, true)
    return
  }
  // 下方副图按用户选择展示 RSI、ATR、MACD（含 DIF/DEA 与柱状图）或成交量，与主图共享时间轴。
  const maColors = [palette.ma5 || '#c89b45', palette.ma20 || '#4c7ec4', palette.ma60 || '#8e6eb8']
  const lowerSeries = props.indicator === 'macd'
    ? [
      { name: 'MACD', type: 'bar', xAxisIndex: 1, yAxisIndex: 1, barMaxWidth: 8, data: props.indicators.map(x => x.macd === null || x.macd === undefined ? null : { value: x.macd, itemStyle: { color: Number(x.macd) >= 0 ? palette.up : palette.down } }) },
      { name: 'DIF', type: 'line', xAxisIndex: 1, yAxisIndex: 1, data: props.indicators.map(x => x.dif), showSymbol: false, lineStyle: { color: palette.dif || '#c89b45', width: 1.35 }, connectNulls: false },
      { name: 'DEA', type: 'line', xAxisIndex: 1, yAxisIndex: 1, data: props.indicators.map(x => x.dea), showSymbol: false, lineStyle: { color: palette.dea || '#4c7ec4', width: 1.35 }, connectNulls: false },
    ]
    : [{
      name: props.indicator === 'rsi' ? 'RSI14' : props.indicator === 'atr' ? 'ATR14' : '成交量',
      type: props.indicator === 'rsi' || props.indicator === 'atr' ? 'line' : 'bar',
      xAxisIndex: 1,
      yAxisIndex: 1,
      barMaxWidth: 8,
      data: props.indicator === 'rsi' ? props.indicators.map(x => x.rsi14) : props.indicator === 'atr' ? props.indicators.map(x => x.atr14) : props.bars.map(x => x.volume),
      showSymbol: false,
      itemStyle: { color: mixColor(palette.muted, palette.surface, .48) },
      lineStyle: { color: palette.accentText, width: 1.5 },
    }]
  const refLines: any[] = []
  if (props.support !== null && props.support !== undefined && Number.isFinite(Number(props.support)) && Number(props.support) > 0) {
    refLines.push({ yAxis: Number(props.support), name: '20期支撑', lineStyle: { color: palette.down, type: 'dashed', width: 1, opacity: .75 }, label: { formatter: '支撑 {c}', position: 'insideEndBottom', color: palette.down, backgroundColor: palette.surface, borderColor: palette.border, borderWidth: 1, borderRadius: 3, padding: [2, 5], fontSize: 10 } })
  }
  if (props.resistance !== null && props.resistance !== undefined && Number.isFinite(Number(props.resistance)) && Number(props.resistance) > 0) {
    refLines.push({ yAxis: Number(props.resistance), name: '20期阻力', lineStyle: { color: palette.up, type: 'dashed', width: 1, opacity: .75 }, label: { formatter: '阻力 {c}', position: 'insideEndTop', color: palette.up, backgroundColor: palette.surface, borderColor: palette.border, borderWidth: 1, borderRadius: 3, padding: [2, 5], fontSize: 10 } })
  }
  const candleSeries: any = { type: 'candlestick', name: '不复权OHLC', data: props.bars.map(x => [x.open, x.close, x.low, x.high]), itemStyle: { color: palette.up, color0: palette.down, borderColor: palette.up, borderColor0: palette.down } }
  if (refLines.length) candleSeries.markLine = { symbol: 'none', silent: true, animation: false, data: refLines }
  chart.setOption({ ...common, legend: { data: props.indicator === 'macd' ? ['MA5', 'MA20', 'MA60', 'DIF', 'DEA'] : ['MA5', 'MA20', 'MA60'], top: 2, right: 20, icon: 'rect', itemWidth: 10, itemHeight: 2, itemGap: 12, textStyle: { color: palette.muted, fontSize: 11 } }, axisPointer: { link: [{ xAxisIndex: 'all' }] }, grid: [{ left: 60, right: 24, top: 36, height: '54%' }, { left: 60, right: 24, top: '73%', height: '14%' }], xAxis: [0, 1].map(i => ({ type: 'category', data: dates, gridIndex: i, boundaryGap: true, axisLine: { lineStyle: { color: palette.border } }, axisLabel: { show: i === 1, hideOverlap: true, color: palette.muted }, axisTick: { show: false } })), yAxis: [{ scale: true, axisLabel: { color: palette.muted }, splitLine: { lineStyle: { color: palette.border, type: 'dashed', opacity: .7 } } }, { gridIndex: 1, scale: true, splitNumber: 2, splitLine: { show: props.indicator === 'macd', lineStyle: { color: palette.border, type: 'solid', opacity: .55 } }, axisLabel: { formatter: compact, color: palette.muted } }], dataZoom: [{ type: 'inside', xAxisIndex: [0, 1], start: Math.max(0, 100 - 10000 / props.bars.length), end: 100 }], series: [candleSeries, ...[5, 20, 60].map((n, i) => ({ type: 'line', name: 'MA' + n, data: props.indicators.map(x => x['ma' + n]), showSymbol: false, lineStyle: { width: 1.25, color: maColors[i] }, connectNulls: false })), ...lowerSeries] }, true)
}
// 挂载后首次绘制，并监听容器尺寸变化以调整画布。
onMounted(() => { draw(); observer = new ResizeObserver(() => chart?.resize()); if (root.value) observer.observe(root.value) })
// 数据引用或副图选择变化时，等待 DOM 更新后重绘。
watch(() => [props.bars, props.indicators, props.curve, props.kind, props.indicator, props.support, props.resistance, appearancePalette.value], async () => { await nextTick(); draw() }, { deep: false })
// 卸载前断开尺寸监听并销毁 ECharts 实例，释放画布资源。
onBeforeUnmount(() => { observer?.disconnect(); chart?.dispose() })
</script>
<!-- 图表提供可访问说明，缺少真实数据时显示明确空状态。 -->
<template><div class="chart-wrap"><div ref="root" class="chart-canvas" role="img" :aria-label="kind === 'equity' ? '模拟权益曲线' : kind === 'trend' ? '指数不复权收盘价与成交量走势' : '证券K线和技术指标图'"></div><div v-if="!hasData" class="chart-empty"><div class="empty-chart-icon"><ChartCandlestick :size="20" /></div><strong>等待真实 K 线数据</strong><span>同步行情后，这里将显示价格与指标</span></div></div></template>
