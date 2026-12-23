package nes

import (
	"math"
	"math/cmplx"
	"testing"
)

const voiceRate = 48000.0

// playVoices runs the APU after setup with the given voices, in mono, and
// returns n samples, after skipping the first half second.
func playVoices(t *testing.T, v Voices, n int, setup func(c *Console)) []float32 {
	c := loadROM(t, cartImage(0))
	ch := make(chan [2]float32, 1<<17)
	c.SetAudioChannel(ch)
	c.SetAudioSampleRate(voiceRate)
	c.SetVoices(v)
	setup(c)
	skip := int(voiceRate / 2)
	for len(ch) < skip+n {
		c.APU.Step()
	}
	out := make([]float32, 0, n)
	for len(ch) > 0 {
		s := <-ch
		if skip > 0 {
			skip--
			continue
		}
		out = append(out, s[0])
	}
	return out[:n]
}

// amplitude measures the amplitude of frequency f in samples taken at
// rate (Goertzel, with a Blackman-Harris window).
func amplitudeAt(samples []float32, f, rate float64) float64 {
	n := len(samples)
	w := 2 * math.Pi * f / rate
	var re, im, norm float64
	for i, s := range samples {
		a := 2 * math.Pi * float64(i) / float64(n)
		win := 0.35875 - 0.48829*math.Cos(a) + 0.14128*math.Cos(2*a) - 0.01168*math.Cos(3*a)
		re += float64(s) * win * math.Cos(w*float64(i))
		im -= float64(s) * win * math.Sin(w*float64(i))
		norm += win
	}
	return 2 * math.Hypot(re, im) / norm
}

func amplitude(samples []float32, f float64) float64 {
	return amplitudeAt(samples, f, voiceRate)
}

func dB(x float64) float64 { return 20 * math.Log10(x) }

// playTriangle plays the triangle at period p, held on.
func playTriangle(p uint16) func(c *Console) {
	return func(c *Console) {
		cpuWrite(c, 0x4015, 0x04)
		cpuWrite(c, 0x4008, 0xFF) // linear counter held
		cpuWrite(c, 0x400A, byte(p))
		cpuWrite(c, 0x400B, byte(p>>8)|0xF8)
	}
}

// TestTriangleVoices checks the voices' shapes, sampled straight from
// the triangle's sequencer (before the mixer and output filters): a
// smooth triangle has odd harmonics at 1/n^2 and none of the staircase's
// step overtones, a sine has none, and both keep the note's loudness.
func TestTriangleVoices(t *testing.T) {
	const period, every = 200, 37 // 278 Hz, sampled at 48372 Hz
	rate := CPUFrequency / float64(every)
	f := CPUFrequency / (32 * float64(period+1))
	c := loadROM(t, cartImage(0))
	playTriangle(period)(c)
	var stairs, smooth, sine []float32
	for i := 0; len(sine) < 1<<14; i++ {
		c.APU.Step()
		if i > 20000 && i%every == 0 {
			c.APU.syncTimers()
			stairs = append(stairs, float32(c.APU.triangle.output()))
			smooth = append(smooth, c.APU.triangleVoice(false))
			sine = append(sine, c.APU.triangleVoice(true))
		}
	}
	note := amplitudeAt(stairs, f, rate)
	for _, v := range []struct {
		name         string
		w            []float32
		third, steps float64 // the 3rd harmonic, and the 31st, in dB
	}{
		{"smooth", smooth, -19.1, -59.8},
		{"sine", sine, -60, -60},
	} {
		a := amplitudeAt(v.w, f, rate)
		third := dB(amplitudeAt(v.w, 3*f, rate) / a)
		steps := dB(amplitudeAt(v.w, 31*f, rate) / a)
		t.Logf("%s: note %+.2f dB, 3rd %.1f dB, 31st %.1f dB", v.name, dB(a/note), third, steps)
		if d := dB(a / note); math.Abs(d) > 0.3 {
			t.Errorf("%s: the note is %+.2f dB against the staircase's", v.name, d)
		}
		if third > v.third+1 || steps > v.steps+3 {
			t.Errorf("%s: 3rd %.1f dB, 31st %.1f dB, want at most %.1f and %.1f", v.name, third, steps, v.third, v.steps)
		}
	}
	if steps := dB(amplitudeAt(stairs, 31*f, rate) / note); steps < -40 {
		t.Errorf("staircase: 31st %.1f dB, want its step overtone", steps)
	}
}

// TestTriangleFades checks that a smooth triangle fades out when the
// game stops it, and in when it starts, instead of jumping.
func TestTriangleFades(t *testing.T) {
	c := loadROM(t, cartImage(0))
	ch := make(chan [2]float32, 1<<17)
	c.SetAudioChannel(ch)
	c.SetAudioSampleRate(voiceRate)
	c.SetVoices(Voices{Triangle: TriangleSmooth})
	playTriangle(400)(c)
	for range 60000 {
		c.APU.Step()
	}
	cpuWrite(c, 0x4015, 0) // stop: the length counter clears
	for range 30000 {
		c.APU.Step()
	}
	playTriangle(400)(c) // and start again
	for range 60000 {
		c.APU.Step()
	}
	var prev float32
	for i := 0; len(ch) > 0; i++ {
		s := (<-ch)[0]
		// a 139 Hz triangle at full level moves about 0.004 a sample
		if d := math.Abs(float64(s - prev)); i > 0 && d > 0.02 {
			t.Fatalf("a jump of %.4f at sample %d", d, i)
		}
		prev = s
	}
}

// playPulse plays pulse 1 at period p, 12.5% duty, full volume.
func playPulse(p uint16) func(c *Console) {
	return func(c *Console) {
		cpuWrite(c, 0x4015, 0x01)
		cpuWrite(c, 0x4000, 0x3F)
		cpuWrite(c, 0x4002, byte(p))
		cpuWrite(c, 0x4003, byte(p>>8)|0xF8)
	}
}

// TestPulseVoices checks that Soft and Warm take the same share of the
// overtones off low and high notes (the filter follows the note), more
// for Warm, and keep the note's own loudness.
func TestPulseVoices(t *testing.T) {
	for _, period := range []uint16{500, 120} { // 223 Hz, 925 Hz
		f := CPUFrequency / (16 * float64(period+1))
		var fundamental, third [3]float64
		for i, v := range []PulseVoice{PulseOriginal, PulseSoft, PulseWarm} {
			w := playVoices(t, Voices{Pulse: v}, 1<<14, playPulse(period))
			fundamental[i] = amplitude(w, f)
			third[i] = dB(amplitude(w, 3*f) / fundamental[i])
		}
		t.Logf("%.0f Hz: 3rd harmonic %.1f, %.1f, %.1f dB", f, third[0], third[1], third[2])
		// two one-pole stages at 4x (Soft) and 2x (Warm) the note take
		// 10log10((1+3^2/4^2)/(1+1/4^2)) = 3.35 dB and
		// 10log10((1+3^2/2^2)/(1+1/2^2)) = 8.13 dB more off the 3rd
		// harmonic than off the note
		if d := third[0] - third[1]; math.Abs(d-3.35) > 0.5 {
			t.Errorf("%.0f Hz: Soft takes %.1f dB off the 3rd harmonic, want 3.35", f, d)
		}
		if d := third[0] - third[2]; math.Abs(d-8.13) > 1 {
			t.Errorf("%.0f Hz: Warm takes %.1f dB off the 3rd harmonic, want 8.13", f, d)
		}
		// the note keeps its level, give or take the mixer: its
		// compression eases as the softened wave's peaks come down
		for i := 1; i < 3; i++ {
			if d := dB(fundamental[i] / fundamental[0]); math.Abs(d) > 1.5 {
				t.Errorf("%.0f Hz: voice %d changes the note by %.2f dB", f, i, d)
			}
		}
	}
}

// TestNoiseSoft checks that Soft noise has less treble and is somewhat
// quieter overall, not silent.
func TestNoiseSoft(t *testing.T) {
	noise := func(c *Console) {
		cpuWrite(c, 0x4015, 0x08)
		cpuWrite(c, 0x400C, 0x3F)
		cpuWrite(c, 0x400E, 0x03) // a hi-hat's rate
		cpuWrite(c, 0x400F, 0xF8)
	}
	rms := func(w []float32) float64 {
		s := 0.0
		for _, v := range w {
			s += float64(v) * float64(v)
		}
		return math.Sqrt(s / float64(len(w)))
	}
	treble := func(w []float32) float64 { // the share of power above 8 kHz, in dB
		x := make([]complex128, len(w))
		for i, v := range w {
			x[i] = complex(float64(v), 0)
		}
		spectrum := fft(x)
		var high, all float64
		for k := 1; k < len(w)/2; k++ {
			p := real(spectrum[k] * cmplx.Conj(spectrum[k]))
			all += p
			if float64(k)*voiceRate/float64(len(w)) > 8000 {
				high += p
			}
		}
		return 10 * math.Log10(high/all)
	}
	orig := playVoices(t, Voices{}, 1<<14, noise)
	soft := playVoices(t, Voices{Noise: NoiseSoft}, 1<<14, noise)
	level := dB(rms(soft) / rms(orig))
	high := treble(soft) - treble(orig)
	t.Logf("soft noise: %.1f dB overall, power above 8 kHz %.1f dB relative", level, high)
	if level < -6 || level > 0 {
		t.Errorf("soft noise is %.1f dB against the original, want -6 to 0 dB", level)
	}
	// two stages at 6 kHz take at least 8.5 dB off at 8 kHz, more above
	if high > -8 {
		t.Errorf("soft noise's treble is %.1f dB relative, want well below", high)
	}
}

// TestVoicePathMatchesMix checks that the per-channel path, with nothing
// reshaped, gives the console's mix: the compression from original
// levels reproduces the non-linear mixer.
func TestVoicePathMatchesMix(t *testing.T) {
	setup := func(c *Console) {
		playPulse(300)(c)
		playTriangle(150)(c)
		cpuWrite(c, 0x4015, 0x0F)
		cpuWrite(c, 0x400C, 0x38) // noise at volume 8
		cpuWrite(c, 0x400E, 0x05)
		cpuWrite(c, 0x400F, 0xF8)
		cpuWrite(c, 0x4011, 0x50) // DMC level 80: ducks the triangle and noise
	}
	orig := playVoices(t, Voices{}, 1<<13, setup)
	c := loadROM(t, cartImage(0))
	ch := make(chan [2]float32, 1<<17)
	c.SetAudioChannel(ch)
	c.SetAudioSampleRate(voiceRate)
	c.SetVoices(Voices{Noise: NoiseSoft})
	c.APU.voice.voices = Voices{} // the per-channel path, nothing reshaped
	setup(c)
	for len(ch) < int(voiceRate/2)+len(orig) {
		c.APU.Step()
	}
	for range int(voiceRate / 2) {
		<-ch
	}
	var diff, total float64
	for i := range orig {
		s := (<-ch)[0]
		diff += math.Abs(float64(s - orig[i]))
		total += math.Abs(float64(orig[i]))
	}
	if r := diff / total; r > 0.02 {
		t.Errorf("the per-channel path differs from the mix by %.1f%%", 100*r)
	}
}

// TestVoiceSwitch checks that switching voices on and off mid-note does
// not jump.
func TestVoiceSwitch(t *testing.T) {
	c := loadROM(t, cartImage(0))
	ch := make(chan [2]float32, 1<<17)
	c.SetAudioChannel(ch)
	c.SetAudioSampleRate(voiceRate)
	playTriangle(400)(c)
	run := func(n int) {
		for range n {
			c.APU.Step()
		}
	}
	run(100000)
	c.SetVoices(Voices{Triangle: TriangleSmooth, Pulse: PulseSoft})
	run(50000)
	c.SetVoices(Voices{})
	run(50000)
	var prev float32
	largest := 0.0
	for i := 0; len(ch) > 0; i++ {
		s := (<-ch)[0]
		if i > 1000 { // the original triangle's start clicks
			largest = math.Max(largest, math.Abs(float64(s-prev)))
		}
		prev = s
	}
	// the staircase's own steps move about 0.011 a sample; a click from
	// switching would be several times that
	if largest > 0.02 {
		t.Errorf("a jump of %.4f between samples", largest)
	}
}
