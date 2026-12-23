package nes

import (
	"bytes"
	"encoding/gob"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"testing"
)

// refAPUStep runs one APU cycle the plain way: every timer is clocked and
// the channels are mixed on every cycle, and the frame sequencer compares
// its counter with every step. APU.Step must end up in the same state,
// with the same samples, while skipping the cycles on which nothing
// happens.
func refAPUStep(apu *APU) {
	apu.cycle++
	if apu.cycle%2 == 0 {
		refPulseTick(&apu.pulse1)
		refPulseTick(&apu.pulse2)
	}
	refNoiseTick(&apu.noise)
	if apu.dmc.enabled {
		apu.dmc.stepTimer()
	}
	refTriangleTick(&apu.triangle)
	apu.timerCycle = apu.cycle // the timers are never behind

	if apu.resetDelay > 0 {
		apu.resetDelay--
		if apu.resetDelay == 0 {
			apu.frameCycle = 0
			if apu.framePeriod == 5 {
				apu.quarterFrame()
				apu.halfFrame()
			}
		}
	}
	apu.frameCycle++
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
	apu.applyLengthWrites()
	if apu.voice.on {
		apu.feedVoices()
	} else {
		apu.mix()
	}
	apu.sampleTime += 1 / apu.sampleRate
	for apu.nextSample < int64(apu.sampleTime) {
		apu.sendSample()
	}
}

func refPulseTick(p *Pulse) {
	if p.timerValue == 0 {
		p.timerValue = p.timerPeriod
		p.dutyValue = (p.dutyValue + 1) % 8
	} else {
		p.timerValue--
	}
}

func refTriangleTick(t *Triangle) {
	if t.timerValue == 0 {
		t.timerValue = t.timerPeriod
		if t.lengthValue > 0 && t.counterValue > 0 {
			t.dutyValue = (t.dutyValue + 1) % 32
		}
	} else {
		t.timerValue--
	}
}

func refNoiseTick(n *Noise) {
	if n.timerValue == 0 {
		n.timerValue = n.timerPeriod - 1
		shift := 1
		if n.mode {
			shift = 6
		}
		feedback := (n.shiftRegister ^ n.shiftRegister>>shift) & 1
		n.shiftRegister = n.shiftRegister>>1 | feedback<<14
	} else {
		n.timerValue--
	}
}

// apuSaved is the part of the APU that goes into a save state.
type apuSaved struct {
	cycle       uint64
	framePeriod byte
	frameCycle  int
	irqInhibit  bool
	frameIRQ    bool
	resetDelay  int
	pulse1      Pulse
	pulse2      Pulse
	triangle    Triangle
	noise       Noise
	dmc         DMC
}

func (apu *APU) saved() apuSaved {
	noise, dmc := apu.noise, apu.dmc
	noise.table, dmc.table = nil, nil // not state
	return apuSaved{
		apu.cycle, apu.framePeriod, apu.frameCycle, apu.irqInhibit, apu.frameIRQ, apu.resetDelay,
		apu.pulse1, apu.pulse2, apu.triangle, noise, dmc,
	}
}

// TestAPUSkipsIdleCycles drives two APUs with the same random register
// accesses, one stepped by APU.Step and one by refAPUStep, and checks that
// they stay in the same state: the IRQ line on every cycle, everything
// else, the samples and the mixed output at random moments (as a sample or a save
// state would see them).
func TestAPUSkipsIdleCycles(t *testing.T) {
	console, err := NewConsole("testdata/instr_test-v5/rom_singles/01-basics.nes")
	if err != nil {
		t.Fatal(err)
	}
	for _, region := range []Region{NTSC, PAL} {
		t.Run(region.String(), func(t *testing.T) { testAPUSkipsIdleCycles(t, console, region) })
	}
}

func testAPUSkipsIdleCycles(t *testing.T, console *Console, region Region) {
	apu, ref := NewAPU(console), NewAPU(console)
	for _, a := range []*APU{apu, ref} {
		a.setTiming(region.timing())
		a.samples = make([][2]float32, 0, 1<<12)
		a.startSamples(region.timing().cpuFrequency/44100, 44100)
	}
	rng := rand.New(rand.NewSource(1))
	// timer periods: mostly realistic, sometimes the extremes
	timerHigh := func() byte {
		if rng.Intn(4) == 0 {
			return byte(rng.Intn(256)) &^ 7 // period below 256
		}
		return byte(rng.Intn(256))
	}
	// busy stretches (a write every 50 cycles) alternate with quiet ones,
	// in which the timers run on for long and the sequencer completes
	var phase, check, writeEvery, checkEvery int
	for i := 0; i < 4000000; i++ {
		if phase--; phase < 0 {
			phase = 1000 + rng.Intn(200000)
			writeEvery = []int{50, 50, 3000, 100000}[rng.Intn(4)]
			checkEvery = []int{100, 40000}[rng.Intn(2)]
		}
		switch r := rng.Intn(writeEvery); {
		case r == 0:
			address := 0x4000 + uint16(rng.Intn(0x18))
			value := byte(rng.Intn(256))
			switch address {
			case 0x4002, 0x4006, 0x400A:
				if rng.Intn(4) == 0 {
					value = byte(rng.Intn(3))
				}
			case 0x4003, 0x4007, 0x400B:
				value = timerHigh()
			case 0x4015:
				if rng.Intn(4) != 0 {
					value &^= 0x10 // the DMC is usually off
				}
			}
			apu.writeRegister(address, value)
			ref.writeRegister(address, value)
		case r == 1 && rng.Intn(10) == 0:
			if a, b := apu.readRegister(0x4015), ref.readRegister(0x4015); a != b {
				t.Fatalf("cycle %d: status %02X, want %02X", i, a, b)
			}
		case r == 2 && rng.Intn(100) == 0:
			// a save state round trip, which must restore what Step
			// derives from the saved state
			var state bytes.Buffer
			apu.Save(gob.NewEncoder(&state))
			apu.timerCycle, apu.frameNext, apu.mixCycle = 0, math.MaxInt, math.MaxUint64
			apu.Load(gob.NewDecoder(&state))
		}
		if rng.Intn(100000) == 0 {
			// settings that switch the way to the output
			v := Voices{}
			if rng.Intn(2) == 0 {
				v = Voices{TriangleVoice(rng.Intn(4)), PulseVoice(rng.Intn(4)), NoiseVoice(rng.Intn(3))}
			}
			apu.setVoices(v)
			ref.setVoices(v)
			width := rng.Float32()
			apu.mixer.setWidth(width)
			ref.mixer.setWidth(width)
			apu.mixCycle = 0 // as Console.SetStereoWidth does
		}
		apu.Step()
		refAPUStep(ref)
		if apu.irqLine() != ref.irqLine() {
			t.Fatalf("cycle %d: IRQ line %v, want %v", i, apu.irqLine(), ref.irqLine())
		}
		if check--; check < 0 {
			check = rng.Intn(checkEvery)
			if !slices.Equal(apu.samples, ref.samples) {
				t.Fatalf("cycle %d: the samples differ", i)
			}
			apu.samples, ref.samples = apu.samples[:0], ref.samples[:0]
			if a, b := apu.output(), ref.output(); a != b {
				t.Fatalf("cycle %d: output %v, want %v", i, a, b)
			}
			if a, b := apu.saved(), ref.saved(); !reflect.DeepEqual(a, b) {
				t.Fatalf("cycle %d: state differs\n got %+v\nwant %+v", i, a, b)
			}
		}
	}
}
