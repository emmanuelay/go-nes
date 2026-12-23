package nes

import "math"

// Voice options change how the APU's channels sound, not what they do:
// the emulated hardware runs as before, and each channel's sound is
// reshaped on its way to the output. With every option at Original the
// sound is exactly the console's.
//
// To shape channels one by one, they are band-limited separately (rather
// than mixed first), then reshaped, then mixed as the console mixes: each
// group (the pulses; the triangle, noise and DMC) goes through its
// non-linear mixer, so loud channels still duck the others in their group.

// TriangleVoice is how the triangle (usually the bass) sounds.
type TriangleVoice int

const (
	TriangleOriginal TriangleVoice = iota // a 32-step staircase: buzzy
	TriangleSmooth                        // a true triangle: rounder
	TriangleSine                          // a sine: a soft sub-bass
)

// PulseVoice is how the two pulse channels (melody and harmony) sound.
type PulseVoice int

const (
	PulseOriginal PulseVoice = iota // square waves, bright and piercing
	PulseSoft                       // treble rolled off above 4x the note
	PulseWarm                       // rolled off above 2x the note
)

// NoiseVoice is how the noise channel (drums, effects) sounds.
type NoiseVoice int

const (
	NoiseOriginal NoiseVoice = iota // harsh
	NoiseSoft                       // low-passed with its rate
)

// Voices is a voice for each channel.
type Voices struct {
	Triangle TriangleVoice
	Pulse    PulseVoice
	Noise    NoiseVoice
}

const (
	// how fast a smooth triangle fades out when the game stops it, and in
	// when it starts again, in seconds (the console's jumps click)
	triangleFade       = 0.003
	noiseSoftMaxCutoff = 6000.0 // Hz
	noiseSoftLevel     = 0.7    // overall level after filtering (-3 dB)
)

// triangleSineAmplitude gives the sine the staircase's fundamental, so it
// is as loud at the note.
var triangleSineAmplitude = func() float64 {
	a := 0.0
	for k, level := range triangleTable {
		// the integral of cos(2 pi x / 32) over step k, times its level
		x0, x1 := 2*math.Pi*float64(k)/32, 2*math.Pi*float64(k+1)/32
		a += float64(level) * (math.Sin(x1) - math.Sin(x0)) * 32 / (2 * math.Pi)
	}
	return a * 2 / 32
}()

// voicePath is the APU's output path while any voice is not Original.
type voicePath struct {
	on       bool
	voices   Voices
	channels [6]bandLimiter // pulse 1, pulse 2, triangle, noise, DMC, expansion
	levels   [5]byte        // the hardware levels last fed
	exp      float32
	changed  bool          // feed every channel at the next cycle
	lowpass  [3][4]float32 // two one-pole stages each: pulse 1, pulse 2, noise
	triangle float32       // the smooth triangle's fade, 0 to 1

	// the sound set, for Custom voices
	sound        SoundSet
	triangleWave *waveTables
	pulseWaves   [4]*waveTables
	pulseVolume  [2]float32 // the pulses' smoothed volumes
	phase        [3]float64 // oscillators: pulse 1, pulse 2, triangle
}

// setVoices switches voices, between output paths if needed, without a
// jump in the output.
func (apu *APU) setVoices(v Voices) {
	p := &apu.voice
	on := v != Voices{}
	if p.triangleWave == nil {
		apu.setSoundSet(DefaultSoundSet())
	}
	switch {
	case on && !p.on:
		levels := apu.levels()
		for k, l := range levels {
			p.channels[k] = bandLimiter{level: float32(l), sum: float32(l)}
		}
		exp := apu.expansionLevel()
		p.channels[5] = bandLimiter{level: exp, sum: exp}
		p.levels, p.exp = levels, exp
		for i, k := range [3]int{0, 1, 3} {
			l := float32(levels[k])
			p.lowpass[i] = [4]float32{l, l, l, l}
		}
		p.triangle = 0
		if t := &apu.triangle; t.timerPeriod >= 3 && t.lengthValue > 0 && t.counterValue > 0 {
			p.triangle = 1
		}
	case !on && p.on:
		apu.left = bandLimiter{level: apu.lastMix[0], sum: apu.lastMix[0]}
		apu.right = bandLimiter{level: apu.lastMix[1], sum: apu.lastMix[1]}
		apu.mixer.changed = true
	}
	p.on, p.voices = on, v
	apu.mixCycle = 0
}

// levels returns the channels' current hardware levels.
func (apu *APU) levels() [5]byte {
	apu.syncTimers()
	return [5]byte{apu.pulse1.output(), apu.pulse2.output(),
		apu.triangle.output(), apu.noise.output(), apu.dmc.output()}
}

func (apu *APU) expansionLevel() float32 {
	if apu.expansion != nil {
		return apu.expansion.audioOutput()
	}
	return 0
}

// feedVoices passes each channel's level changes this cycle to its band
// limiter.
func (apu *APU) feedVoices() {
	p := &apu.voice
	levels, exp := apu.levels(), apu.expansionLevel()
	t := apu.sampleTime
	for k, l := range levels {
		if l != p.levels[k] || p.changed {
			p.channels[k].set(t, float32(l))
		}
	}
	if exp != p.exp || p.changed {
		p.channels[5].set(t, exp)
	}
	p.levels, p.exp, p.changed = levels, exp, false
}

// voiceSample takes sample i from the channels, reshapes and mixes them.
func (apu *APU) voiceSample(i int64) (left, right float32) {
	p := &apu.voice
	rate := apu.timing.cpuFrequency / apu.sampleRate // samples per second
	var level [6]float32
	for k := range level {
		level[k] = p.channels[k].take(i)
	}
	voice := level
	if p.voices.Pulse == PulseCustom {
		voice[0], voice[1] = apu.customPulse(0, rate), apu.customPulse(1, rate)
	} else if v := p.voices.Pulse; v != PulseOriginal {
		mult := float32(4)
		if v == PulseWarm {
			mult = 2
		}
		for k, pulse := range [2]*Pulse{&apu.pulse1, &apu.pulse2} {
			f := apu.timing.cpuFrequency / (16 * float64(pulse.timerPeriod+1))
			// two one-pole stages lose 1+1/mult^2 at the note itself:
			// give it back, so notes keep their loudness
			voice[k] = lowpass(&p.lowpass[k], level[k], f*float64(mult), rate) * (1 + 1/(mult*mult))
		}
	}
	if v := p.voices.Triangle; v != TriangleOriginal {
		t := &apu.triangle
		target := float32(0)
		if t.timerPeriod >= 3 && t.lengthValue > 0 && t.counterValue > 0 {
			target = 1
		}
		p.triangle += (target - p.triangle) * float32(1-math.Exp(-1/(triangleFade*rate)))
		if v == TriangleCustom {
			voice[2] = apu.customTriangle(rate) * p.triangle
		} else {
			voice[2] = apu.triangleVoice(v == TriangleSine) * p.triangle
		}
	}
	if p.voices.Noise == NoiseCustom {
		voice[3] = apu.customNoise(level[3], rate)
	} else if p.voices.Noise == NoiseSoft {
		clock := apu.timing.cpuFrequency / float64(max(apu.noise.timerPeriod, 1))
		cutoff := min(max(clock/4, 200), noiseSoftMaxCutoff)
		// make up some of the power the filter takes: noise is spread
		// evenly up to half its clock rate (or what the output holds)
		width := min(clock/2, rate/2)
		gain := float32(math.Sqrt(width / (cutoff * math.Pi / 4)))
		voice[3] = lowpass(&p.lowpass[2], level[3], cutoff, rate) * min(max(gain, 1), 2.5) * noiseSoftLevel
	}
	// the console's compression of each group
	pulseScale := compression(voice[0]+voice[1], 95.52, 8128)
	tndScale := compression(3*voice[2]+2*voice[3]+voice[4], 163.67, 24329)
	parts := [6]float32{
		pulseScale * voice[0], pulseScale * voice[1],
		tndScale * 3 * voice[2], tndScale * 2 * voice[3], tndScale * voice[4],
		voice[5],
	}
	return apu.mixer.mixParts(parts)
}

// compression returns the console's mixer output per unit of input s
// (out = a / (b/s + 100)): about a/b for small inputs, less as they grow.
func compression(s, a, b float32) float32 {
	if s <= 0 {
		return a / b
	}
	return a / (b + 100*s)
}

// lowpass runs x through two one-pole low-pass stages at cutoff Hz
// (bilinear transform: silent at half the sample rate). state holds each
// stage's last input and output.
func lowpass(state *[4]float32, x float32, cutoff, rate float64) float32 {
	cutoff = min(max(cutoff, 20), 0.45*rate)
	k := math.Tan(math.Pi * cutoff / rate)
	b, c := float32(k/(1+k)), float32((1-k)/(1+k))
	for s := 0; s < 4; s += 2 {
		y := b*(x+state[s]) + c*state[s+1]
		state[s], state[s+1] = x, y
		x = y
	}
	return x
}

// triangleVoice is the triangle's level as a smooth triangle or a sine,
// from where its sequencer is in its 32 steps. Stopped, it holds its
// place, as the hardware's staircase does.
func (apu *APU) triangleVoice(sine bool) float32 {
	x := apu.trianglePosition()
	if sine {
		// peaks between steps 31 and 0, as the staircase's two 15s do
		return float32(7.5 + triangleSineAmplitude*math.Cos(2*math.Pi*x/32))
	}
	// a line through the middles of the steps
	y := x - 0.5
	k := math.Floor(y)
	a := float32(y - k)
	i := (int(k) + 32) % 32
	return float32(triangleTable[i])*(1-a) + float32(triangleTable[(i+1)%32])*a
}

// trianglePosition is where the triangle's sequencer is, in steps (0 to
// 32): the step, plus how far the timer is through it. Stopped, it is the
// middle of its step.
func (apu *APU) trianglePosition() float64 {
	t := &apu.triangle
	if t.lengthValue > 0 && t.counterValue > 0 {
		return float64(t.dutyValue) + float64(t.timerPeriod-t.timerValue)/float64(t.timerPeriod+1)
	}
	return float64(t.dutyValue) + 0.5
}

// SetSoundSet changes the design Custom voices play.
func (console *Console) SetSoundSet(s SoundSet) {
	console.APU.setSoundSet(s)
}
