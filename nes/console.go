package nes

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"image"
	"image/color"
	"os"
	"path"
)

type Console struct {
	CPU         *CPU
	APU         *APU
	PPU         *PPU
	Cartridge   *Cartridge
	Controller1 *Controller
	Controller2 *Controller
	Mapper      Mapper
	RAM         []byte
	ahead       *snapshot // where RunAhead rewinds to, reused every frame

	region   Region
	timing   *regionTiming
	palPhase int // PAL: CPU cycles since the last one with 4 PPU dots (0-4)

	nameTables nameTableMapper // set if the mapper supplies the nametables
	cpuWatcher cpuWriteWatcher // set if the mapper listens to PPU writes
}

func NewConsole(path string) (*Console, error) {
	cartridge, err := LoadNESFile(path)
	if err != nil {
		return nil, err
	}
	ram := make([]byte, 2048)
	controller1 := NewController()
	controller2 := NewController()
	console := Console{
		Cartridge:   cartridge,
		Controller1: controller1,
		Controller2: controller2,
		RAM:         ram,
	}
	mapper, err := NewMapper(&console)
	if err != nil {
		return nil, err
	}
	console.Mapper = mapper
	console.CPU = NewCPU(&console)
	console.APU = NewAPU(&console)
	if m, ok := mapper.(expansionAudio); ok {
		console.APU.expansion = m
	}
	if m, ok := mapper.(cpuCycleMapper); ok {
		console.CPU.mapperCycle = m.cpuCycle
	}
	console.PPU = NewPPU(&console)
	if m, ok := mapper.(ppuBusMapper); ok {
		console.PPU.busHook = m.ppuBus
	}
	if m, ok := mapper.(nameTableMapper); ok {
		console.nameTables = m
	}
	if m, ok := mapper.(cpuWriteWatcher); ok {
		console.cpuWatcher = m
	}
	console.SetRegion(detectRegion(cartridge, path))
	return &console, nil
}

// Region returns the console's region.
func (console *Console) Region() Region {
	return console.region
}

// SetRegion makes the console an NTSC or a PAL one. NewConsole picks the
// region the game was made for; change it before running, or reset after.
func (console *Console) SetRegion(r Region) {
	console.region = r
	console.timing = r.timing()
	console.PPU.timing = console.timing
	console.APU.setTiming(console.timing)
	if console.PPU.ScanLine > console.timing.preLine {
		console.PPU.ScanLine = console.timing.preLine
	}
}

// CPUFrequency is the CPU clock of the console's region, in Hz.
func (console *Console) CPUFrequency() float64 {
	return console.timing.cpuFrequency
}

// FrameRate is the console's frames per second.
func (console *Console) FrameRate() float64 {
	return console.region.FrameRate()
}

// ppuDots returns how many PPU dots the CPU cycle ending now runs: 3, or
// on PAL 3.2 on average (4 on every fifth cycle).
func (console *Console) ppuDots() int {
	if !console.timing.fifthDot {
		return 3
	}
	console.palPhase++
	if console.palPhase == 5 {
		console.palPhase = 0
		return 4
	}
	return 3
}

func (console *Console) Reset() {
	console.CPU.Reset()
}

func (console *Console) Step() int {
	return console.CPU.Step()
}

// runPPU runs the PPU for n dots.
func (console *Console) runPPU(n int) {
	for range n {
		console.PPU.Step()
	}
}

// ppuDotsBeforeAccess is how many of a CPU cycle's 3 PPU dots run before
// the CPU's memory access; the rest run after it, before the interrupt
// lines are sampled. Tuned against ppu_vbl_nmi and cpu_interrupts_v2.
const ppuDotsBeforeAccess = 0

func (console *Console) StepFrame() int {
	cpuCycles := 0
	frame := console.PPU.Frame
	for frame == console.PPU.Frame {
		cpuCycles += console.Step()
	}
	return cpuCycles
}

func (console *Console) StepSeconds(seconds float64) {
	cycles := int(console.CPUFrequency() * seconds)
	for cycles > 0 {
		cycles -= console.Step()
	}
}

func (console *Console) Buffer() *image.RGBA {
	return console.PPU.front
}

func (console *Console) BackgroundColor() color.RGBA {
	return Palette[console.PPU.readPalette(0)%64]
}

func (console *Console) SetButtons1(buttons [8]bool) {
	console.Controller1.SetButtons(buttons)
}

func (console *Console) SetButtons2(buttons [8]bool) {
	console.Controller2.SetButtons(buttons)
}

// SetAudioChannel makes the console send the samples it produces,
// stereo pairs, left then right, to channel, dropping those it has no room for, or nowhere if it is nil.
// It ends what SetAudioBuffer set up: the last of the two called decides
// where the samples go.
func (console *Console) SetAudioChannel(channel chan [2]float32) {
	console.APU.channel = channel
	console.APU.samples = nil
}

// SetAudioBuffer makes the console keep the samples it produces, up to
// size of them, for ReadAudio instead of sending them to the audio
// channel. A front end that collects them once per frame saves a channel
// operation, with its lock, per sample on either side.
func (console *Console) SetAudioBuffer(size int) {
	console.APU.samples = make([][2]float32, 0, size)
}

// ReadAudio moves the oldest samples kept by SetAudioBuffer to dst, as
// many as fit, and returns how many it moved.
func (console *Console) ReadAudio(dst [][2]float32) int {
	apu := console.APU
	n := copy(dst, apu.samples)
	apu.samples = apu.samples[:copy(apu.samples, apu.samples[n:])]
	return n
}

// SetStereoWidth spreads the sound channels across the stereo field, as
// the console's single output can't: 0 is mono, as on the console; 1
// puts the pulses well apart, the noise and DMC a little to the sides,
// and the triangle and any cartridge sound in the middle.
func (console *Console) SetStereoWidth(width float64) {
	console.APU.mixer.setWidth(float32(min(max(width, 0), 1)))
	console.APU.mixCycle = 0
}

// SetVoices changes how the sound channels sound; the zero Voices (all
// Original) is the console's own sound.
func (console *Console) SetVoices(v Voices) {
	console.APU.setVoices(v)
}

// AdjustAudioSampleRate changes how many samples per emulated second the
// APU produces, without resetting its filters, to keep the audio output
// fed when the emulation runs slightly off the NES's own speed.
func (console *Console) AdjustAudioSampleRate(sampleRate float64) {
	if sampleRate > 0 && console.APU.sampleRate > 0 {
		console.APU.sampleRate = console.CPUFrequency() / sampleRate
	}
}

// SetAudioSampleRate starts sound output at sampleRate samples per
// second, or turns it off with 0.
func (console *Console) SetAudioSampleRate(sampleRate float64) {
	if sampleRate <= 0 {
		console.APU.sampleRate = 0
		return
	}
	// CPU cycles per sample
	console.APU.startSamples(console.CPUFrequency()/sampleRate, sampleRate)
}

// RunAhead shows what the next frames would look like: it runs frames
// more frames with the buttons as they are and no sound, so Buffer has
// the last of them, then rewinds the console to where it was. Games
// react to a button a frame or more after it is pressed; showing frames
// ahead hides that delay. The error is always nil: it is from when the
// console was rewound by way of a save state, which could fail.
func (console *Console) RunAhead(frames int) error {
	if console.ahead == nil {
		console.ahead = new(snapshot)
	}
	state := console.ahead
	state.save(console)
	console.APU.muted = true
	for i := 0; i < frames; i++ {
		console.StepFrame()
	}
	console.APU.muted = false
	state.restore(console)
	return nil
}

// SaveState writes a save state to filename. The file is written under
// another name and renamed, so a save that fails or is interrupted leaves
// the previous one as it was.
func (console *Console) SaveState(filename string) error {
	// encoded in memory first: Save does not report every failed write
	var state bytes.Buffer
	if err := console.Save(gob.NewEncoder(&state)); err != nil {
		return err
	}
	dir, name := path.Split(filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// under a name of its own: both front ends keep their saves in
	// ~/.nes, and two saves of one file at once must not share it
	file, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // unless renamed
	_, err = file.Write(state.Bytes())
	if err == nil {
		err = file.Chmod(0644)
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}

// saveHeader starts every save state. Save states from before it existed
// start with RAM instead and fail to decode it, so they are rejected
// without changing the console.
type saveHeader struct {
	Version int
}

// saveVersion changes whenever the save state layout does.
const saveVersion = 6

func (console *Console) Save(encoder *gob.Encoder) error {
	encoder.Encode(saveHeader{saveVersion})
	encoder.Encode(console.RAM)
	console.CPU.Save(encoder)
	console.APU.Save(encoder)
	console.PPU.Save(encoder)
	console.Cartridge.Save(encoder)
	console.Mapper.Save(encoder)
	encoder.Encode(true)
	// state added later goes after the end marker, so older saves still
	// load (without it) and older versions ignore it
	encoder.Encode(extraState{
		Controllers: [2]controllerState{console.Controller1.state(), console.Controller2.state()},
		SpriteRows:  console.PPU.spriteRows,
		SpriteLow:   console.PPU.spriteLow,
		PALPhase:    console.palPhase,
	})
	if m, ok := console.Mapper.(extraSaver); ok {
		return m.saveExtra(encoder)
	}
	return nil
}

// extraState is the part of a save state that came after the end marker.
type extraState struct {
	Controllers [2]controllerState
	SpriteRows  [8]int
	SpriteLow   byte
	PALPhase    int
}

// extraSaver is implemented by mappers with state that came after the
// end marker.
type extraSaver interface {
	saveExtra(encoder *gob.Encoder) error
	loadExtra(decoder *gob.Decoder) error
}

func (console *Console) LoadState(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := gob.NewDecoder(file)
	return console.Load(decoder)
}

// Load replaces the console's state with a save state. If it fails, the
// console is left as it was, as long as the save is of the game it is
// running: the ROM itself is in a save state too, and is not put back.
func (console *Console) Load(decoder *gob.Decoder) (err error) {
	var header saveHeader
	if err := decoder.Decode(&header); err != nil {
		return fmt.Errorf("unsupported save state: %w", err)
	}
	if header.Version != saveVersion {
		return fmt.Errorf("unsupported save state version %d", header.Version)
	}
	// a save that was cut short fails part of the way in: put back what
	// it had replaced by then
	var undo snapshot
	undo.save(console)
	defer func() {
		if err != nil {
			undo.restore(console)
		}
	}()
	decoder.Decode(&console.RAM)
	console.CPU.Load(decoder)
	console.APU.Load(decoder)
	console.PPU.Load(decoder)
	console.Cartridge.Load(decoder)
	console.Mapper.Load(decoder)
	var dummy bool
	if err := decoder.Decode(&dummy); err != nil {
		return err
	}
	var extra extraState
	if decoder.Decode(&extra) != nil {
		return nil // an older save
	}
	console.Controller1.setState(extra.Controllers[0])
	console.Controller2.setState(extra.Controllers[1])
	console.PPU.spriteRows = extra.SpriteRows
	console.PPU.spriteLow = extra.SpriteLow
	console.palPhase = extra.PALPhase
	if m, ok := console.Mapper.(extraSaver); ok {
		m.loadExtra(decoder)
	}
	return nil
}
