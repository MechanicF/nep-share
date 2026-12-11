import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import SpeedGauge from '@/components/SpeedGauge.vue'
import { gaugeScaleMax } from '@/utils/speedGauge'

describe('gaugeScaleMax', () => {
  it('picks the smallest step covering peak x1.2', () => {
    expect(gaugeScaleMax(0)).toBe(5)
    expect(gaugeScaleMax(4)).toBe(5)
    expect(gaugeScaleMax(5)).toBe(10)
    expect(gaugeScaleMax(20)).toBe(25)
    expect(gaugeScaleMax(50)).toBe(100)
    expect(gaugeScaleMax(100)).toBe(200)
    expect(gaugeScaleMax(800)).toBe(1000)
    expect(gaugeScaleMax(2000)).toBe(5000)
    expect(gaugeScaleMax(4000)).toBe(5000)
    expect(gaugeScaleMax(4500)).toBe(10000)
    expect(gaugeScaleMax(9000)).toBe(10000)
  })
})

describe('SpeedGauge', () => {
  const baseProps = {
    value: 0,
    max: 100,
    running: false,
    nodeName: '电信-01',
    ispLabel: '电信',
    status: 'idle' as const,
    footer: '',
  }

  it('renders the node name, ISP label and idle state', () => {
    const wrapper = mount(SpeedGauge, { props: baseProps })
    expect(wrapper.find('.node').text()).toContain('电信-01')
    expect(wrapper.find('.node').text()).toContain('电信')
    expect(wrapper.find('.note').text()).toContain('待测速')
    expect(wrapper.find('.big-num').text()).toBe('0.0')
    expect(wrapper.find('.unit').text()).toBe('Mbps')
  })

  it('shows tick labels for the scale max', () => {
    const wrapper = mount(SpeedGauge, { props: { ...baseProps, max: 100 } })
    const labels = wrapper.findAll('.tick-label').map(el => el.text())
    expect(labels).toEqual(['0', '25', '50', '75', '100'])
  })

  it('points the needle at the value and shows it when idle', () => {
    const wrapper = mount(SpeedGauge, { props: { ...baseProps, value: 50, max: 100 } })
    expect(wrapper.find('.big-num').text()).toBe('50.0')
    const needle = wrapper.find('.needle')
    // frac 0.5 -> angle 270° (top): needle end (100, 105-56=49).
    expect(Number(needle.attributes('x2'))).toBeCloseTo(100, 0)
    expect(Number(needle.attributes('y2'))).toBeCloseTo(49, 0)
    expect(wrapper.find('.progress').exists()).toBe(true)
  })

  it('snaps to the final value when a run ends', async () => {
    const wrapper = mount(SpeedGauge, {
      props: { ...baseProps, value: 0, running: true, status: 'running' as const },
    })
    await wrapper.setProps({ value: 80, running: false, status: 'done' as const })
    expect(wrapper.find('.big-num').text()).toBe('80.0')
    expect(wrapper.find('.note').text()).toContain('测速完成')
  })
})
