package nes

import (
	"encoding/gob"
	"math"
)

var lengthTable = []byte{
	10, 254, 20, 2, 40, 4, 80, 6, 160, 8, 60, 10, 14, 12, 26, 14,
	12, 16, 24, 18, 48, 20, 96, 22, 192, 24, 72, 26, 16, 28, 32, 30,
}

var dutyTable = [][]byte{
	{0, 1, 0, 0, 0, 0, 0, 0},
	{0, 1, 1, 0, 0, 0, 0, 0},
	{0, 1, 1, 1, 1, 0, 0, 0},
	{1, 0, 0, 1, 1, 1, 1, 1},
}

var triangleTable = []byte{
	15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0,
	0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
}

var noiseTable = []uint16{
	4, 8, 16, 32, 64, 96, 128, 160, 202, 254, 380, 508, 762, 1016, 2034, 4068,
}

// DMC output rates in CPU cycles per bit (NTSC)
var dmcTable = []uint16{
	428, 380, 340, 320, 286, 254, 226, 214, 190, 160, 142, 128, 106, 84, 72, 54,
}

// Frame sequencer steps, in CPU cycles since the sequencer was reset
// (NTSC). Quarter frames clock envelopes and the triangle's linear
// counter; half frames also clock length counters and sweeps.
const (
	frameStep1   = 7457
	frameStep2   = 14913
	frameStep3   = 22371
	frameStep4   = 29829 // 4-step mode: last step (IRQ on 29828-29830)
	frameStep5   = 37281 // 5-step mode: last step
	frameLength4 = 29830
	frameLength5 = 37282
)

var pulseTable [31]float32
var tndTable [203]float32

func init() {
	for i := 0; i < 31; i++ {
		pulseTable[i] = 95.52 / (8128.0/float32(i) + 100)
	}
	for i := 0; i < 203; i++ {
		tndTable[i] = 163.67 / (24329.0/float32(i) + 100)
	}
}

// APU

type APU struct {
	console     *Console
	channel     chan [2]float32 // stereo samples: left, right
	samples     [][2]float32    // where they go instead if SetAudioBuffer set it up
	sampleRate  float64         // CPU cycles per audio sample (0: no audio)
	muted       bool            // no samples are produced (while running ahead)
	sampleTime  float64         // the current cycle's time, in output samples
	nextSample  int64           // the next sample to send
	left, right bandLimiter
	filters     [2]FilterChain
	mixer       mixer
	voice       voicePath  // the output path while voices are reshaped
	lastMix     [2]float32 // the last sample, before the filters
	pulse1      Pulse
	pulse2      Pulse
	triangle    Triangle
	noise       Noise
	dmc         DMC
	cycle       uint64
	framePeriod byte           // 4 or 5 step sequence
	frameCycle  int            // CPU cycles since the sequencer was reset
	irqInhibit  bool           // $4017 bit 6
	frameIRQ    bool           // frame interrupt flag ($4015 bit 6)
	resetDelay  int            // CPU cycles until a $4017 write resets the sequencer
	expansion   expansionAudio // the cartridge's sound chip, if any
	timing      *regionTiming

	// derived from the state above, not saved
	timerCycle    uint64 // cycle the channel timers have run to (see syncTimers)
	frameNext     int    // frameCycle of the sequencer's next step (see scheduleFrameStep)
	lengthPending bool   // a write to a length counter may wait for the end of the cycle
	mixCycle      uint64 // the channels' levels stay as last mixed until this cycle (see mixLevels)
}

func NewAPU(console *Console) *APU {
	apu := APU{}
	apu.console = console
	apu.noise.shiftRegister = 1
	apu.pulse1.channel = 1
	apu.pulse2.channel = 2
	apu.framePeriod = 4
	apu.dmc.cpu = console.CPU
	apu.setTiming(&ntscTiming)
	apu.dmc.tickPeriod = dmcTable[0]
	return &apu
}

// setTiming switches the APU to a region's timing. The noise and DMC
// periods already set keep their values until they are written again.
func (apu *APU) setTiming(t *regionTiming) {
	apu.timing = t
	apu.noise.table = t.noise
	apu.dmc.table = t.dmc
	apu.scheduleFrameStep()
}

func (apu *APU) Save(encoder *gob.Encoder) error {
	apu.syncTimers()
	encoder.Encode(apu.cycle)
	encoder.Encode(apu.framePeriod)
	encoder.Encode(apu.frameCycle)
	encoder.Encode(apu.irqInhibit)
	encoder.Encode(apu.frameIRQ)
	encoder.Encode(apu.resetDelay)
	apu.pulse1.Save(encoder)
	apu.pulse2.Save(encoder)
	apu.triangle.Save(encoder)
	apu.noise.Save(encoder)
	apu.dmc.Save(encoder)
	return nil
}

func (apu *APU) Load(decoder *gob.Decoder) error {
	decoder.Decode(&apu.cycle)
	decoder.Decode(&apu.framePeriod)
	decoder.Decode(&apu.frameCycle)
	decoder.Decode(&apu.irqInhibit)
	decoder.Decode(&apu.frameIRQ)
	decoder.Decode(&apu.resetDelay)
	apu.pulse1.Load(decoder)
	apu.pulse2.Load(decoder)
	apu.triangle.Load(decoder)
	apu.noise.Load(decoder)
	apu.dmc.Load(decoder)
	// the timers in a save are up to date, and the rest follows from the
	// loaded state
	apu.timerCycle = apu.cycle
	apu.mixCycle = 0
	apu.scheduleFrameStep()
	return nil
}

func (apu *APU) Step() {
	apu.cycle++
	if apu.dmc.enabled {
		level := apu.dmc.value
		apu.dmc.stepTimer()
		if apu.dmc.value != level {
			apu.mixCycle = 0
		}
	}
	// the frame sequencer has nothing to do on most cycles
	apu.frameCycle++
	if apu.frameCycle >= apu.frameNext {
		apu.stepFrameCounter()
	}
	if apu.lengthPending {
		apu.applyLengthWrites()
	}
	if apu.sampleRate > 0 && !apu.muted {
		if apu.cycle >= apu.mixCycle {
			apu.mixLevels()
		}
		apu.sampleTime += 1 / apu.sampleRate
		for apu.nextSample < int64(apu.sampleTime) {
			apu.sendSample()
		}
	}
}

// applyLengthWrites makes this cycle's writes to the length counters take
// effect, after the sequencer clocked them.
func (apu *APU) applyLengthWrites() {
	apu.lengthPending = false
	apu.syncTimers()
	apu.mixCycle = 0
	apu.pulse1.length.apply(&apu.pulse1.lengthValue, &apu.pulse1.lengthEnabled)
	apu.pulse2.length.apply(&apu.pulse2.lengthValue, &apu.pulse2.lengthEnabled)
	apu.triangle.length.apply(&apu.triangle.lengthValue, &apu.triangle.lengthEnabled)
	apu.noise.length.apply(&apu.noise.lengthValue, &apu.noise.lengthEnabled)
}

// mixLevels passes the channels' levels on to the output, and works out
// until when they stay as they are: until a timer moves an audible
// channel's sequence on. Whatever else changes a level (a register write,
// the frame sequencer, the DMC, a setting) sets mixCycle to 0. A
// cartridge's sound chip can change its output on any cycle.
func (apu *APU) mixLevels() {
	apu.syncTimers()
	if apu.voice.on {
		apu.feedVoices()
	} else {
		apu.mix()
	}
	if apu.expansion != nil {
		return
	}
	next := uint64(math.MaxUint64)
	// the pulse timers are clocked on even cycles only
	if apu.pulse1.volume() != 0 {
		next = min(next, (apu.cycle/2+uint64(apu.pulse1.timerValue)+1)*2)
	}
	if apu.pulse2.volume() != 0 {
		next = min(next, (apu.cycle/2+uint64(apu.pulse2.timerValue)+1)*2)
	}
	if apu.triangle.audible() {
		next = min(next, apu.cycle+uint64(apu.triangle.timerValue)+1)
	}
	if apu.noise.volume() != 0 {
		next = min(next, apu.cycle+uint64(apu.noise.timerValue)+1)
	}
	apu.mixCycle = next
}

// startSamples restarts sample output at rate CPU cycles per sample, with
// fresh filters for sampleRate samples per second.
func (apu *APU) startSamples(rate, sampleRate float64) {
	apu.sampleRate = rate
	apu.sampleTime, apu.nextSample = 0, 0
	apu.left, apu.right = bandLimiter{}, bandLimiter{}
	apu.voice.channels = [6]bandLimiter{}
	apu.voice.lowpass = [3][4]float32{}
	apu.voice.triangle = 0
	apu.voice.changed = true
	for i := range apu.filters {
		apu.filters[i] = FilterChain{
			HighPassFilter(float32(sampleRate), 90),
			HighPassFilter(float32(sampleRate), 440),
			LowPassFilter(float32(sampleRate), 14000),
		}
	}
	apu.mixer.changed = true
	apu.mixCycle = 0
}

// sendSample hands the next sample to the front end: it is kept in
// samples for ReadAudio if SetAudioBuffer set that up, and sent to the
// channel otherwise.
func (apu *APU) sendSample() {
	i := apu.nextSample
	apu.nextSample++
	var l, r float32
	if apu.voice.on {
		apu.syncTimers() // voices follow the sequences between their steps
		l, r = apu.voiceSample(i)
	} else {
		l, r = apu.left.take(i), apu.right.take(i)
	}
	apu.lastMix = [2]float32{l, r}
	sample := [2]float32{apu.filters[0].Step(l), apu.filters[1].Step(r)}
	if apu.samples != nil {
		// like a full channel, a full buffer drops the sample
		if len(apu.samples) < cap(apu.samples) {
			apu.samples = append(apu.samples, sample)
		}
		return
	}
	select {
	case apu.channel <- sample:
	default:
	}
}

// mix feeds the channels' current output to the band limiters, panned.
func (apu *APU) mix() {
	m := &apu.mixer
	levels := [5]byte{apu.pulse1.output(), apu.pulse2.output(),
		apu.triangle.output(), apu.noise.output(), apu.dmc.output()}
	var exp float32
	if apu.expansion != nil {
		exp = apu.expansion.audioOutput()
	}
	if levels == m.levels && exp == m.exp && !m.changed {
		return
	}
	m.levels, m.exp, m.changed = levels, exp, false
	l, r := m.mix(levels, exp)
	apu.left.set(apu.sampleTime, l)
	apu.right.set(apu.sampleTime, r)
}

// output is the mono mix of all channels, as on the console.
func (apu *APU) output() float32 {
	apu.syncTimers()
	p1 := apu.pulse1.output()
	p2 := apu.pulse2.output()
	t := apu.triangle.output()
	n := apu.noise.output()
	d := apu.dmc.output()
	pulseOut := pulseTable[p1+p2]
	tndOut := tndTable[3*t+2*n+d]
	if apu.expansion != nil {
		return pulseOut + tndOut + apu.expansion.audioOutput()
	}
	return pulseOut + tndOut
}

// stepFrameCounter runs the frame sequencer on the cycles it has something
// to do: on its steps (frameCycle has reached frameNext) and while a reset
// is pending.
//
// 4-step mode: quarter, half, quarter, half + frame IRQ
// 5-step mode: quarter, half, quarter, (nothing), half
func (apu *APU) stepFrameCounter() {
	if apu.resetDelay > 0 {
		apu.resetDelay--
		if apu.resetDelay == 0 {
			apu.frameCycle = 1 // this cycle is the first of the new sequence
			if apu.framePeriod == 5 {
				apu.quarterFrame()
				apu.halfFrame()
			}
		}
	}
	t := apu.timing
	switch apu.frameCycle {
	case t.frameStep1, t.frameStep3:
		apu.quarterFrame()
	case t.frameStep2:
		apu.quarterFrame()
		apu.halfFrame()
	}
	if apu.framePeriod == 4 {
		switch apu.frameCycle {
		case t.frameStep4 - 1:
			apu.setFrameIRQ()
		case t.frameStep4:
			apu.quarterFrame()
			apu.halfFrame()
			apu.setFrameIRQ()
		case t.frameLength4:
			apu.setFrameIRQ()
			apu.frameCycle = 0
		}
	} else {
		switch apu.frameCycle {
		case t.frameStep5:
			apu.quarterFrame()
			apu.halfFrame()
		case t.frameLength5:
			apu.frameCycle = 0
		}
	}
	apu.scheduleFrameStep()
}

// scheduleFrameStep sets frameNext to the sequencer's next step after
// frameCycle, so the cycles in between can skip stepFrameCounter. It must
// be called whenever frameCycle jumps, the mode or the region changes or a
// reset is scheduled.
func (apu *APU) scheduleFrameStep() {
	if apu.resetDelay > 0 {
		apu.frameNext = 0 // every cycle counts down to the reset
		return
	}
	// the frameCycle values on which stepFrameCounter does something
	t := apu.timing
	steps := [...]int{t.frameStep1, t.frameStep2, t.frameStep3, t.frameStep4 - 1, t.frameStep4, t.frameLength4}
	if apu.framePeriod != 4 {
		steps = [...]int{t.frameStep1, t.frameStep2, t.frameStep3, t.frameStep5, t.frameLength5, t.frameLength5}
	}
	for _, step := range steps {
		if step > apu.frameCycle {
			apu.frameNext = step
			return
		}
	}
	// past the last step (the mode changed late in the sequence): nothing
	// happens until the sequencer is reset
	apu.frameNext = math.MaxInt
}

func (apu *APU) quarterFrame() {
	apu.syncTimers()
	apu.mixCycle = 0
	apu.stepEnvelope()
}

func (apu *APU) halfFrame() {
	apu.syncTimers()
	apu.mixCycle = 0
	apu.stepSweep()
	apu.stepLength()
}

// syncTimers runs the pulse, triangle and noise timers up to the current
// cycle. They only matter when they move a channel that is heard, and what
// they count with only changes on register writes and frame sequencer
// steps, so they are run in one go before each of those instead of on
// every CPU cycle.
func (apu *APU) syncTimers() {
	cycles := apu.cycle - apu.timerCycle
	if cycles == 0 {
		return
	}
	// the pulse timers are clocked on even cycles only
	ticks := apu.cycle/2 - apu.timerCycle/2
	apu.timerCycle = apu.cycle
	apu.pulse1.stepTimer(ticks)
	apu.pulse2.stepTimer(ticks)
	// the noise and DMC periods are in CPU cycles
	apu.noise.stepTimer(cycles)
	apu.triangle.stepTimer(cycles)
}

func (apu *APU) stepEnvelope() {
	apu.pulse1.stepEnvelope()
	apu.pulse2.stepEnvelope()
	apu.triangle.stepCounter()
	apu.noise.stepEnvelope()
}

func (apu *APU) stepSweep() {
	apu.pulse1.stepSweep()
	apu.pulse2.stepSweep()
}

func (apu *APU) stepLength() {
	apu.pulse1.stepLength()
	apu.pulse2.stepLength()
	apu.triangle.stepLength()
	apu.noise.stepLength()
}

func (apu *APU) setFrameIRQ() {
	if !apu.irqInhibit {
		apu.frameIRQ = true
	}
}

// irqLine reports whether the APU is asserting the CPU's IRQ line. Unlike
// NMI, IRQ is level triggered: it stays asserted until acknowledged.
func (apu *APU) irqLine() bool {
	return apu.frameIRQ || apu.dmc.interrupt
}

func (apu *APU) readRegister(address uint16) byte {
	switch address {
	case 0x4015:
		return apu.readStatus()
		// default:
		// 	log.Fatalf("unhandled apu register read at address: 0x%04X", address)
	}
	return 0
}

func (apu *APU) writeRegister(address uint16, value byte) {
	apu.syncTimers()
	apu.mixCycle = 0
	apu.lengthPending = true
	switch address {
	case 0x4000:
		apu.pulse1.writeControl(value)
	case 0x4001:
		apu.pulse1.writeSweep(value)
	case 0x4002:
		apu.pulse1.writeTimerLow(value)
	case 0x4003:
		apu.pulse1.writeTimerHigh(value)
	case 0x4004:
		apu.pulse2.writeControl(value)
	case 0x4005:
		apu.pulse2.writeSweep(value)
	case 0x4006:
		apu.pulse2.writeTimerLow(value)
	case 0x4007:
		apu.pulse2.writeTimerHigh(value)
	case 0x4008:
		apu.triangle.writeControl(value)
	case 0x4009:
	case 0x4010:
		apu.dmc.writeControl(value)
	case 0x4011:
		apu.dmc.writeValue(value)
	case 0x4012:
		apu.dmc.writeAddress(value)
	case 0x4013:
		apu.dmc.writeLength(value)
	case 0x400A:
		apu.triangle.writeTimerLow(value)
	case 0x400B:
		apu.triangle.writeTimerHigh(value)
	case 0x400C:
		apu.noise.writeControl(value)
	case 0x400D:
	case 0x400E:
		apu.noise.writePeriod(value)
	case 0x400F:
		apu.noise.writeLength(value)
	case 0x4015:
		apu.writeControl(value)
	case 0x4017:
		apu.writeFrameCounter(value)
		// default:
		// 	log.Fatalf("unhandled apu register write at address: 0x%04X", address)
	}
}

func (apu *APU) readStatus() byte {
	var result byte
	if apu.pulse1.lengthValue > 0 {
		result |= 1
	}
	if apu.pulse2.lengthValue > 0 {
		result |= 2
	}
	if apu.triangle.lengthValue > 0 {
		result |= 4
	}
	if apu.noise.lengthValue > 0 {
		result |= 8
	}
	if apu.dmc.currentLength > 0 {
		result |= 16
	}
	if apu.frameIRQ {
		result |= 64
	}
	if apu.dmc.interrupt {
		result |= 128
	}
	// reading acknowledges the frame interrupt
	apu.frameIRQ = false
	return result
}

func (apu *APU) writeControl(value byte) {
	apu.pulse1.enabled = value&1 == 1
	apu.pulse2.enabled = value&2 == 2
	apu.triangle.enabled = value&4 == 4
	apu.noise.enabled = value&8 == 8
	apu.dmc.enabled = value&16 == 16
	apu.dmc.interrupt = false
	if !apu.pulse1.enabled {
		apu.pulse1.lengthValue = 0
	}
	if !apu.pulse2.enabled {
		apu.pulse2.lengthValue = 0
	}
	if !apu.triangle.enabled {
		apu.triangle.lengthValue = 0
	}
	if !apu.noise.enabled {
		apu.noise.lengthValue = 0
	}
	if !apu.dmc.enabled {
		apu.dmc.currentLength = 0
	} else {
		if apu.dmc.currentLength == 0 {
			apu.dmc.restart()
		}
	}
}

func (apu *APU) writeFrameCounter(value byte) {
	apu.framePeriod = 4 + (value>>7)&1
	apu.irqInhibit = (value>>6)&1 == 1
	if apu.irqInhibit {
		apu.frameIRQ = false
	}
	// the sequencer resets 3 or 4 CPU cycles later, depending on whether
	// the write lands on an APU cycle boundary; in 5-step mode the reset
	// also clocks a quarter and half frame
	if apu.cycle%2 == 0 {
		apu.resetDelay = frameResetDelayEven
	} else {
		apu.resetDelay = frameResetDelayOdd
	}
	apu.scheduleFrameStep()
}

// Delays before a $4017 write resets the frame sequencer. Hardware takes 3
// or 4 CPU cycles; the values are one higher because stepFrameCounter also
// counts the reset cycle itself. Tuned against apu_test 4-6.
const (
	frameResetDelayEven = 4
	frameResetDelayOdd  = 5
)

// lengthWrite holds a CPU write to a channel's length counter (its halt
// flag, or a reload) until the end of the CPU cycle. The frame sequencer
// clocks the counter first: a halt changed in the cycle it is clocked
// applies after the clock, and a reload written while the clock decrements
// the counter is lost (pal_apu_tests 10 and 11).
type lengthWrite struct {
	haltSet    bool
	halt       bool
	reloadSet  bool
	reloadTo   byte
	reloadFrom byte // the counter's value when the reload was written
}

func (w *lengthWrite) setHalt(halt bool) {
	w.haltSet, w.halt = true, halt
}

func (w *lengthWrite) reload(index, current byte) {
	w.reloadSet, w.reloadTo, w.reloadFrom = true, lengthTable[index], current
}

// apply makes the writes of this cycle take effect, after the clock.
func (w *lengthWrite) apply(length *byte, enabled *bool) {
	if w.reloadSet && *length == w.reloadFrom {
		*length = w.reloadTo // not clocked in this cycle
	}
	if w.haltSet {
		*enabled = !w.halt
	}
	*w = lengthWrite{}
}

// Pulse

type Pulse struct {
	length          lengthWrite
	enabled         bool
	channel         byte
	lengthEnabled   bool
	lengthValue     byte
	timerPeriod     uint16
	timerValue      uint16
	dutyMode        byte
	dutyValue       byte
	sweepReload     bool
	sweepEnabled    bool
	sweepNegate     bool
	sweepShift      byte
	sweepPeriod     byte
	sweepValue      byte
	envelopeEnabled bool
	envelopeLoop    bool
	envelopeStart   bool
	envelopePeriod  byte
	envelopeValue   byte
	envelopeVolume  byte
	constantVolume  byte
}

func (p *Pulse) Save(encoder *gob.Encoder) error {
	encoder.Encode(p.enabled)
	encoder.Encode(p.channel)
	encoder.Encode(p.lengthEnabled)
	encoder.Encode(p.lengthValue)
	encoder.Encode(p.timerPeriod)
	encoder.Encode(p.timerValue)
	encoder.Encode(p.dutyMode)
	encoder.Encode(p.dutyValue)
	encoder.Encode(p.sweepReload)
	encoder.Encode(p.sweepEnabled)
	encoder.Encode(p.sweepNegate)
	encoder.Encode(p.sweepShift)
	encoder.Encode(p.sweepPeriod)
	encoder.Encode(p.sweepValue)
	encoder.Encode(p.envelopeEnabled)
	encoder.Encode(p.envelopeLoop)
	encoder.Encode(p.envelopeStart)
	encoder.Encode(p.envelopePeriod)
	encoder.Encode(p.envelopeValue)
	encoder.Encode(p.envelopeVolume)
	encoder.Encode(p.constantVolume)
	return nil
}

func (p *Pulse) Load(decoder *gob.Decoder) error {
	decoder.Decode(&p.enabled)
	decoder.Decode(&p.channel)
	decoder.Decode(&p.lengthEnabled)
	decoder.Decode(&p.lengthValue)
	decoder.Decode(&p.timerPeriod)
	decoder.Decode(&p.timerValue)
	decoder.Decode(&p.dutyMode)
	decoder.Decode(&p.dutyValue)
	decoder.Decode(&p.sweepReload)
	decoder.Decode(&p.sweepEnabled)
	decoder.Decode(&p.sweepNegate)
	decoder.Decode(&p.sweepShift)
	decoder.Decode(&p.sweepPeriod)
	decoder.Decode(&p.sweepValue)
	decoder.Decode(&p.envelopeEnabled)
	decoder.Decode(&p.envelopeLoop)
	decoder.Decode(&p.envelopeStart)
	decoder.Decode(&p.envelopePeriod)
	decoder.Decode(&p.envelopeValue)
	decoder.Decode(&p.envelopeVolume)
	decoder.Decode(&p.constantVolume)
	return nil
}

func (p *Pulse) writeControl(value byte) {
	p.dutyMode = (value >> 6) & 3
	p.length.setHalt(value&0x20 != 0)
	p.envelopeLoop = (value>>5)&1 == 1
	p.envelopeEnabled = (value>>4)&1 == 0
	p.envelopePeriod = value & 15
	p.constantVolume = value & 15
	p.envelopeStart = true
}

func (p *Pulse) writeSweep(value byte) {
	p.sweepEnabled = (value>>7)&1 == 1
	p.sweepPeriod = (value>>4)&7 + 1
	p.sweepNegate = (value>>3)&1 == 1
	p.sweepShift = value & 7
	p.sweepReload = true
}

func (p *Pulse) writeTimerLow(value byte) {
	p.timerPeriod = (p.timerPeriod & 0xFF00) | uint16(value)
}

func (p *Pulse) writeTimerHigh(value byte) {
	if p.enabled {
		p.length.reload(value>>3, p.lengthValue)
	}
	p.timerPeriod = (p.timerPeriod & 0x00FF) | (uint16(value&7) << 8)
	p.envelopeStart = true
	p.dutyValue = 0
}

// stepTimer clocks the timer ticks times. The timer counts down from
// timerPeriod and steps the duty sequence on the tick after reaching zero.
func (p *Pulse) stepTimer(ticks uint64) {
	if ticks <= uint64(p.timerValue) {
		p.timerValue -= uint16(ticks)
		return
	}
	// it reloads once now, and again every period+1 ticks
	ticks -= uint64(p.timerValue) + 1
	period := uint64(p.timerPeriod) + 1
	p.dutyValue = byte((uint64(p.dutyValue) + 1 + ticks/period) % 8)
	p.timerValue = p.timerPeriod - uint16(ticks%period)
}

func (p *Pulse) stepEnvelope() {
	if p.envelopeStart {
		p.envelopeVolume = 15
		p.envelopeValue = p.envelopePeriod
		p.envelopeStart = false
	} else if p.envelopeValue > 0 {
		p.envelopeValue--
	} else {
		if p.envelopeVolume > 0 {
			p.envelopeVolume--
		} else if p.envelopeLoop {
			p.envelopeVolume = 15
		}
		p.envelopeValue = p.envelopePeriod
	}
}

func (p *Pulse) stepSweep() {
	if p.sweepReload {
		if p.sweepEnabled && p.sweepValue == 0 {
			p.sweep()
		}
		p.sweepValue = p.sweepPeriod
		p.sweepReload = false
	} else if p.sweepValue > 0 {
		p.sweepValue--
	} else {
		if p.sweepEnabled {
			p.sweep()
		}
		p.sweepValue = p.sweepPeriod
	}
}

func (p *Pulse) stepLength() {
	if p.lengthEnabled && p.lengthValue > 0 {
		p.lengthValue--
	}
}

func (p *Pulse) sweep() {
	delta := p.timerPeriod >> p.sweepShift
	if p.sweepNegate {
		p.timerPeriod -= delta
		if p.channel == 1 {
			p.timerPeriod--
		}
	} else {
		p.timerPeriod += delta
	}
}

func (p *Pulse) output() byte {
	if dutyTable[p.dutyMode][p.dutyValue] == 0 {
		return 0
	}
	return p.volume()
}

// volume is the channel's level while its duty sequence is high.
func (p *Pulse) volume() byte {
	if !p.enabled {
		return 0
	}
	if p.lengthValue == 0 {
		return 0
	}
	if p.timerPeriod < 8 || p.timerPeriod > 0x7FF {
		return 0
	}
	// if !p.sweepNegate && p.timerPeriod+(p.timerPeriod>>p.sweepShift) > 0x7FF {
	// 	return 0
	// }
	if p.envelopeEnabled {
		return p.envelopeVolume
	} else {
		return p.constantVolume
	}
}

// Triangle

type Triangle struct {
	length        lengthWrite
	enabled       bool
	lengthEnabled bool
	lengthValue   byte
	timerPeriod   uint16
	timerValue    uint16
	dutyValue     byte
	counterPeriod byte
	counterValue  byte
	counterReload bool
}

func (t *Triangle) Save(encoder *gob.Encoder) error {
	encoder.Encode(t.enabled)
	encoder.Encode(t.lengthEnabled)
	encoder.Encode(t.lengthValue)
	encoder.Encode(t.timerPeriod)
	encoder.Encode(t.timerValue)
	encoder.Encode(t.dutyValue)
	encoder.Encode(t.counterPeriod)
	encoder.Encode(t.counterValue)
	encoder.Encode(t.counterReload)
	return nil
}

func (t *Triangle) Load(decoder *gob.Decoder) error {
	decoder.Decode(&t.enabled)
	decoder.Decode(&t.lengthEnabled)
	decoder.Decode(&t.lengthValue)
	decoder.Decode(&t.timerPeriod)
	decoder.Decode(&t.timerValue)
	decoder.Decode(&t.dutyValue)
	decoder.Decode(&t.counterPeriod)
	decoder.Decode(&t.counterValue)
	decoder.Decode(&t.counterReload)
	return nil
}

func (t *Triangle) writeControl(value byte) {
	t.length.setHalt(value&0x80 != 0)
	t.counterPeriod = value & 0x7F
}

func (t *Triangle) writeTimerLow(value byte) {
	t.timerPeriod = (t.timerPeriod & 0xFF00) | uint16(value)
}

func (t *Triangle) writeTimerHigh(value byte) {
	if t.enabled {
		t.length.reload(value>>3, t.lengthValue)
	}
	t.timerPeriod = (t.timerPeriod & 0x00FF) | (uint16(value&7) << 8)
	t.timerValue = t.timerPeriod
	t.counterReload = true
}

// stepTimer clocks the timer ticks times, like Pulse.stepTimer. The
// sequence only advances while both counters are running.
func (t *Triangle) stepTimer(ticks uint64) {
	if ticks <= uint64(t.timerValue) {
		t.timerValue -= uint16(ticks)
		return
	}
	ticks -= uint64(t.timerValue) + 1
	period := uint64(t.timerPeriod) + 1
	if t.lengthValue > 0 && t.counterValue > 0 {
		t.dutyValue = byte((uint64(t.dutyValue) + 1 + ticks/period) % 32)
	}
	t.timerValue = t.timerPeriod - uint16(ticks%period)
}

func (t *Triangle) stepLength() {
	if t.lengthEnabled && t.lengthValue > 0 {
		t.lengthValue--
	}
}

func (t *Triangle) stepCounter() {
	if t.counterReload {
		t.counterValue = t.counterPeriod
	} else if t.counterValue > 0 {
		t.counterValue--
	}
	if t.lengthEnabled {
		t.counterReload = false
	}
}

func (t *Triangle) output() byte {
	if !t.audible() {
		return 0
	}
	return triangleTable[t.dutyValue]
}

// audible reports whether the channel's level follows its sequence.
func (t *Triangle) audible() bool {
	return t.enabled && t.timerPeriod >= 3 && t.lengthValue != 0 && t.counterValue != 0
}

// Noise

type Noise struct {
	length          lengthWrite
	table           []uint16 // periods, by region
	enabled         bool
	mode            bool
	shiftRegister   uint16
	lengthEnabled   bool
	lengthValue     byte
	timerPeriod     uint16
	timerValue      uint16
	envelopeEnabled bool
	envelopeLoop    bool
	envelopeStart   bool
	envelopePeriod  byte
	envelopeValue   byte
	envelopeVolume  byte
	constantVolume  byte
}

func (n *Noise) Save(encoder *gob.Encoder) error {
	encoder.Encode(n.enabled)
	encoder.Encode(n.mode)
	encoder.Encode(n.shiftRegister)
	encoder.Encode(n.lengthEnabled)
	encoder.Encode(n.lengthValue)
	encoder.Encode(n.timerPeriod)
	encoder.Encode(n.timerValue)
	encoder.Encode(n.envelopeEnabled)
	encoder.Encode(n.envelopeLoop)
	encoder.Encode(n.envelopeStart)
	encoder.Encode(n.envelopePeriod)
	encoder.Encode(n.envelopeValue)
	encoder.Encode(n.envelopeVolume)
	encoder.Encode(n.constantVolume)
	return nil
}

func (n *Noise) Load(decoder *gob.Decoder) error {
	decoder.Decode(&n.enabled)
	decoder.Decode(&n.mode)
	decoder.Decode(&n.shiftRegister)
	decoder.Decode(&n.lengthEnabled)
	decoder.Decode(&n.lengthValue)
	decoder.Decode(&n.timerPeriod)
	decoder.Decode(&n.timerValue)
	decoder.Decode(&n.envelopeEnabled)
	decoder.Decode(&n.envelopeLoop)
	decoder.Decode(&n.envelopeStart)
	decoder.Decode(&n.envelopePeriod)
	decoder.Decode(&n.envelopeValue)
	decoder.Decode(&n.envelopeVolume)
	decoder.Decode(&n.constantVolume)
	return nil
}

func (n *Noise) writeControl(value byte) {
	n.length.setHalt(value&0x20 != 0)
	n.envelopeLoop = (value>>5)&1 == 1
	n.envelopeEnabled = (value>>4)&1 == 0
	n.envelopePeriod = value & 15
	n.constantVolume = value & 15
	n.envelopeStart = true
}

func (n *Noise) writePeriod(value byte) {
	n.mode = value&0x80 == 0x80
	n.timerPeriod = n.table[value&0x0F]
}

func (n *Noise) writeLength(value byte) {
	if n.enabled {
		n.length.reload(value>>3, n.lengthValue)
	}
	n.envelopeStart = true
}

// stepTimer clocks the timer ticks times, shifting the register each time
// it reloads: every timerPeriod ticks.
func (n *Noise) stepTimer(ticks uint64) {
	for ticks > uint64(n.timerValue) {
		ticks -= uint64(n.timerValue) + 1
		n.timerValue = n.timerPeriod - 1
		var shift byte
		if n.mode {
			shift = 6
		} else {
			shift = 1
		}
		b1 := n.shiftRegister & 1
		b2 := (n.shiftRegister >> shift) & 1
		n.shiftRegister >>= 1
		n.shiftRegister |= (b1 ^ b2) << 14
	}
	n.timerValue -= uint16(ticks)
}

func (n *Noise) stepEnvelope() {
	if n.envelopeStart {
		n.envelopeVolume = 15
		n.envelopeValue = n.envelopePeriod
		n.envelopeStart = false
	} else if n.envelopeValue > 0 {
		n.envelopeValue--
	} else {
		if n.envelopeVolume > 0 {
			n.envelopeVolume--
		} else if n.envelopeLoop {
			n.envelopeVolume = 15
		}
		n.envelopeValue = n.envelopePeriod
	}
}

func (n *Noise) stepLength() {
	if n.lengthEnabled && n.lengthValue > 0 {
		n.lengthValue--
	}
}

func (n *Noise) output() byte {
	if n.shiftRegister&1 == 1 {
		return 0
	}
	return n.volume()
}

// volume is the channel's level while the shift register's low bit is 0.
func (n *Noise) volume() byte {
	if !n.enabled {
		return 0
	}
	if n.lengthValue == 0 {
		return 0
	}
	if n.envelopeEnabled {
		return n.envelopeVolume
	} else {
		return n.constantVolume
	}
}

// DMC

type DMC struct {
	table          []uint16 // rates, by region
	cpu            *CPU
	enabled        bool
	value          byte
	sampleAddress  uint16
	sampleLength   uint16
	currentAddress uint16
	currentLength  uint16
	shiftRegister  byte
	bitCount       byte
	tickPeriod     uint16
	tickValue      uint16
	loop           bool
	irq            bool // IRQ enabled ($4010 bit 7)
	interrupt      bool // interrupt flag ($4015 bit 7)
}

func (d *DMC) Save(encoder *gob.Encoder) error {
	encoder.Encode(d.enabled)
	encoder.Encode(d.value)
	encoder.Encode(d.sampleAddress)
	encoder.Encode(d.sampleLength)
	encoder.Encode(d.currentAddress)
	encoder.Encode(d.currentLength)
	encoder.Encode(d.shiftRegister)
	encoder.Encode(d.bitCount)
	encoder.Encode(d.tickPeriod)
	encoder.Encode(d.tickValue)
	encoder.Encode(d.loop)
	encoder.Encode(d.irq)
	encoder.Encode(d.interrupt)
	return nil
}

func (d *DMC) Load(decoder *gob.Decoder) error {
	decoder.Decode(&d.enabled)
	decoder.Decode(&d.value)
	decoder.Decode(&d.sampleAddress)
	decoder.Decode(&d.sampleLength)
	decoder.Decode(&d.currentAddress)
	decoder.Decode(&d.currentLength)
	decoder.Decode(&d.shiftRegister)
	decoder.Decode(&d.bitCount)
	decoder.Decode(&d.tickPeriod)
	decoder.Decode(&d.tickValue)
	decoder.Decode(&d.loop)
	decoder.Decode(&d.irq)
	decoder.Decode(&d.interrupt)
	return nil
}

func (d *DMC) writeControl(value byte) {
	d.irq = value&0x80 == 0x80
	if !d.irq {
		d.interrupt = false
	}
	d.loop = value&0x40 == 0x40
	d.tickPeriod = d.table[value&0x0F]
}

func (d *DMC) writeValue(value byte) {
	d.value = value & 0x7F
}

func (d *DMC) writeAddress(value byte) {
	// Sample address = %11AAAAAA.AA000000
	d.sampleAddress = 0xC000 | (uint16(value) << 6)
}

func (d *DMC) writeLength(value byte) {
	// Sample length = %0000LLLL.LLLL0001
	d.sampleLength = (uint16(value) << 4) | 1
}

func (d *DMC) restart() {
	d.currentAddress = d.sampleAddress
	d.currentLength = d.sampleLength
}

// stepTimer runs the channel for one CPU cycle while it is enabled.
func (d *DMC) stepTimer() {
	if d.currentLength > 0 && d.bitCount == 0 {
		d.stepReader()
	}
	if d.tickValue == 0 {
		d.tickValue = d.tickPeriod - 1
		d.stepShifter()
	} else {
		d.tickValue--
	}
}

// stepReader fetches the next sample byte into the empty shift register,
// stalling the CPU.
func (d *DMC) stepReader() {
	d.cpu.stall += 4
	d.shiftRegister = d.cpu.Read(d.currentAddress)
	d.bitCount = 8
	d.currentAddress++
	if d.currentAddress == 0 {
		d.currentAddress = 0x8000
	}
	d.currentLength--
	if d.currentLength == 0 {
		if d.loop {
			d.restart()
		} else if d.irq {
			d.interrupt = true
		}
	}
}

func (d *DMC) stepShifter() {
	if d.bitCount == 0 {
		return
	}
	if d.shiftRegister&1 == 1 {
		if d.value <= 125 {
			d.value += 2
		}
	} else {
		if d.value >= 2 {
			d.value -= 2
		}
	}
	d.shiftRegister >>= 1
	d.bitCount--
}

func (d *DMC) output() byte {
	return d.value
}

// The stereo mixer. The console mixes its channels to mono through two
// non-linear resistor networks: one for the pulses, one for the triangle,
// noise and DMC. To pan the channels, each group's output is split among
// its channels in proportion to their linear contributions, which keeps
// the non-linearity and gives exactly the console's mono mix when
// nothing is panned.

// Pan positions at full stereo width, from -1 (left) to 1 (right): pulse
// 1, pulse 2, triangle, noise, DMC, expansion sound.
var stereoLayout = [6]float32{-0.6, 0.6, 0, 0.25, -0.25, 0}

type mixer struct {
	gains   [2][6]float32 // left and right gain per channel
	stereo  bool          // any channel panned
	levels  [5]byte       // the last levels mixed
	exp     float32
	changed bool // the gains changed since the last mix
}

// setWidth spreads the channels across the stereo field: 0 is mono, 1 the
// full stereoLayout.
func (m *mixer) setWidth(width float32) {
	m.stereo = width != 0
	for i, pan := range stereoLayout {
		p := min(max(pan*width, -1), 1)
		// balance law: the near side keeps full level, the far side fades
		m.gains[0][i] = min(1, 1-p)
		m.gains[1][i] = min(1, 1+p)
	}
	m.changed = true
}

// the channels' linear output per level step (NESdev wiki, APU Mixer)
var mixWeights = [5]float32{0.00752, 0.00752, 0.00851, 0.00494, 0.00335}

func (m *mixer) mix(levels [5]byte, exp float32) (left, right float32) {
	pulse := pulseTable[levels[0]+levels[1]]
	tnd := tndTable[3*int(levels[2])+2*int(levels[3])+int(levels[4])]
	if !m.stereo {
		mono := pulse + tnd + exp
		return mono, mono
	}
	var lin [5]float32
	for i, v := range levels {
		lin[i] = float32(v) * mixWeights[i]
	}
	// scale each group's linear parts to its non-linear total
	var scale [5]float32
	if s := lin[0] + lin[1]; s > 0 {
		scale[0], scale[1] = pulse/s, pulse/s
	}
	if s := lin[2] + lin[3] + lin[4]; s > 0 {
		scale[2], scale[3], scale[4] = tnd/s, tnd/s, tnd/s
	}
	for i := range lin {
		left += lin[i] * scale[i] * m.gains[0][i]
		right += lin[i] * scale[i] * m.gains[1][i]
	}
	return left + exp*m.gains[0][5], right + exp*m.gains[1][5]
}

// mixParts pans and sums the channels' parts of the output: pulse 1,
// pulse 2, triangle, noise, DMC, expansion sound.
func (m *mixer) mixParts(parts [6]float32) (left, right float32) {
	if !m.stereo {
		var mono float32
		for _, v := range parts {
			mono += v
		}
		return mono, mono
	}
	for k, v := range parts {
		left += v * m.gains[0][k]
		right += v * m.gains[1][k]
	}
	return left, right
}
