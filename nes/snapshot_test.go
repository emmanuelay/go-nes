package nes

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

// rewindROMs are test ROMs that keep busy what the animated program
// leaves alone: the registers of the mappers that have more than a bank
// number, CHR RAM, PRG RAM, the MMC3's IRQ and the DMC.
var rewindROMs = []string{
	"holy_mapperel/M1_P512K_CR8K_S32K.nes",
	"holy_mapperel/M2_P128K_CR8K_V.nes",
	"holy_mapperel/M4_P128K_CR32K.nes",
	"holy_mapperel/M9_P128K_C64K.nes",
	"holy_mapperel/M10_P128K_C64K_S8K.nes",
	"holy_mapperel/M11_P64K_CR32K_V.nes",
	"holy_mapperel/M28_P512K_CR32K.nes",
	"holy_mapperel/M69_P128K_C64K_S8K.nes",
	"holy_mapperel/M118_P128K_C64K.nes",
	"mmc3_test_2/4-scanline_timing.nes",
	"apu_test/rom_singles/7-dmc_basics.nes",
}

// animatedProgram draws a screen of tiles, puts all 64 sprites on a few
// lines and starts a tone; from then on, every frame, it scrolls the
// screen, changes the pitch and reads a button, so no two frames look or
// sound alike. It runs at $E000 and leaves the mapper's registers alone.
var animatedProgram = []byte{
	0x78, 0xD8, 0xA2, 0xFF, 0x9A, // SEI; CLD; LDX #$FF; TXS
	0x2C, 0x02, 0x20, 0x10, 0xFB, // wait for vblank: BIT $2002; BPL
	0x2C, 0x02, 0x20, 0x10, 0xFB, // and for the next
	0xA9, 0x3F, 0x8D, 0x06, 0x20, 0xA9, 0x00, 0x8D, 0x06, 0x20, // $2006 = $3F00
	0xAA,                               // TAX
	0x8E, 0x07, 0x20, 0xE8, 0xE0, 0x20, // palette entry X = colour X: STX $2007; INX; CPX #32
	0xD0, 0xF8, // BNE
	0xA9, 0x20, 0x8D, 0x06, 0x20, 0xA9, 0x00, 0x8D, 0x06, 0x20, // $2006 = $2000
	0xA2, 0x00, 0xA0, 0x04, // LDX #0; LDY #4
	0x8E, 0x07, 0x20, 0xE8, 0xD0, 0xFA, // tiles 0-255, four times: STX $2007; INX; BNE
	0x88, 0xD0, 0xF7, // DEY; BNE
	0xA9, 0x00, 0x8D, 0x03, 0x20, 0xAA, // $2003 = 0; TAX
	0x8A, 0x29, 0x03, 0x09, 0x60, 0x8D, 0x04, 0x20, // sprite X: y = 96 + X%4
	0x8E, 0x04, 0x20, // tile X
	0x8A, 0x29, 0x03, 0x8D, 0x04, 0x20, // palette X%4
	0x8A, 0x0A, 0x0A, 0x8D, 0x04, 0x20, // x = X*4
	0xE8, 0xE0, 0x40, 0xD0, 0xE4, // INX; CPX #64; BNE
	0xA9, 0x0F, 0x8D, 0x15, 0x40, // $4015 = $0F: channels on
	0xA9, 0xBF, 0x8D, 0x00, 0x40, // $4000 = $BF: pulse 1 at full volume
	0xA9, 0xFD, 0x8D, 0x02, 0x40, // $4002 = $FD
	0xA9, 0x08, 0x8D, 0x03, 0x40, // $4003 = $08
	0xA9, 0x88, 0x8D, 0x00, 0x20, // $2000 = $88: NMI on, sprites at $1000
	0xA9, 0x1E, 0x8D, 0x01, 0x20, // $2001 = $1E: rendering on
	0xE6, 0x10, 0x4C, 0x79, 0xE0, // $E079: INC $10; JMP $E079
	0xE6, 0x11, 0xA5, 0x11, // $E07E, NMI: INC $11; LDA $11
	0x8D, 0x05, 0x20, 0x8D, 0x05, 0x20, // scroll: STA $2005, twice
	0x8D, 0x02, 0x40, // pitch: STA $4002
	0xAD, 0x16, 0x40, // a button: LDA $4016
	0x40, // $E08E, IRQ too: RTI
}

// newAnimatedConsole builds a cartridge for the given mapper with 32 KiB
// of PRG ROM, animatedProgram in every 8 KiB bank of it, and 8 KiB of CHR
// ROM with a different pattern in every tile.
func newAnimatedConsole(t testing.TB, mapper byte) *Console {
	t.Helper()
	bank := make([]byte, 0x2000)
	copy(bank, animatedProgram)
	copy(bank[0x1FFA:], []byte{0x7E, 0xE0, 0x00, 0xE0, 0x8E, 0xE0}) // NMI, reset, IRQ
	chr := make([]byte, 0x2000)
	for i := range chr {
		chr[i] = byte(i>>4) ^ byte(i*5)
	}
	data := []byte{'N', 'E', 'S', 0x1A, 2, 1, mapper << 4, mapper & 0xF0, 0, 0, 0, 0, 0, 0, 0, 0}
	for range 4 {
		data = append(data, bank...)
	}
	data = append(data, chr...)
	path := filepath.Join(t.TempDir(), "animated.nes")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	console, err := NewConsole(path)
	if err != nil {
		t.Fatal(err)
	}
	return console
}

// TestRunAhead checks that running ahead is invisible: a console that
// does it stays the same, in its save state, sound and picture, as one
// that never does. So must one that rewinds by way of a save state,
// which shows that save states leave nothing out. Every mapper runs the
// animated program, for the picture; rewindROMs use the mappers.
func TestRunAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test ROMs in short mode")
	}
	for number := range 256 {
		cartridge := &Cartridge{Mapper: byte(number), PRG: make([]byte, 0x8000), CHR: make([]byte, 0x2000)}
		if _, err := NewMapper(&Console{Cartridge: cartridge}); err != nil {
			continue
		}
		newConsole := func(t *testing.T) *Console {
			console := newAnimatedConsole(t, byte(number))
			if number == 5 {
				// extended attributes, the split screen and a
				// scanline IRQ: more MMC5 state on the move
				for _, w := range [][2]uint16{
					{0x5104, 1}, {0x5200, 0x85}, {0x5201, 0x40}, {0x5203, 100}, {0x5204, 0x80},
				} {
					cpuWrite(console, w[0], byte(w[1]))
				}
			}
			return console
		}
		t.Run(fmt.Sprintf("animated/mapper%d", number), func(t *testing.T) {
			t.Parallel()
			if pictures := testRewind(t, false, newConsole); pictures < 12 {
				t.Errorf("only %d different pictures: the program is not animated", pictures)
			}
		})
		// the sprites past the 8th on a line are not in save states,
		// but running ahead has to rewind them too. The mapper only
		// matters where pattern reads change its state.
		if number == 0 || number == 5 || number == 9 {
			t.Run(fmt.Sprintf("animated/mapper%d/NoSpriteLimit", number), func(t *testing.T) {
				t.Parallel()
				testRewind(t, true, newConsole)
			})
		}
	}
	for _, rom := range rewindROMs {
		t.Run(rom, func(t *testing.T) {
			t.Parallel()
			testRewind(t, false, func(t *testing.T) *Console {
				console, err := NewConsole(filepath.Join("testdata", rom))
				if err != nil {
					t.Fatal(err)
				}
				return console
			})
		})
	}
}

// gobRunAhead is RunAhead the way it first worked, by way of a save
// state. Save states have no pixels; the test puts the unfinished frame
// back by hand.
func gobRunAhead(console *Console, frames int) error {
	back := slices.Clone(console.PPU.back.Pix)
	var state bytes.Buffer
	if err := console.Save(gob.NewEncoder(&state)); err != nil {
		return err
	}
	console.APU.muted = true
	for range frames {
		console.StepFrame()
	}
	console.APU.muted = false
	if err := console.Load(gob.NewDecoder(&state)); err != nil {
		return err
	}
	copy(console.PPU.back.Pix, back)
	return nil
}

// saveBytes returns the console's save state.
func saveBytes(t *testing.T, console *Console) []byte {
	t.Helper()
	var state bytes.Buffer
	if err := console.Save(gob.NewEncoder(&state)); err != nil {
		t.Fatal(err)
	}
	return state.Bytes()
}

// rewindSteps is what testRewind does after each frame: how many frames
// it runs ahead, and from which line of the next frame (0: from where
// StepFrame stops). Line 240 is when a whole frame waits to be shown. A
// step that doesn't run ahead shows the frame drawn after the last rewind.
var rewindSteps = []struct {
	ahead int
	line  int
}{
	{1, 0}, {0, 0}, {2, 0}, {0, 0},
	{3, 100}, {0, 0}, {2, 240}, {0, 0},
}

// testRewind runs a plain console next to one that runs ahead with
// RunAhead and, unless noSpriteLimit is set, one that does with
// gobRunAhead, and compares them after every frame. It returns how many
// different pictures the plain console showed.
func testRewind(t *testing.T, noSpriteLimit bool, newConsole func(t *testing.T) *Console) int {
	type player struct {
		name    string
		ahead   func(console *Console, frames int) error
		console *Console
		audio   chan [2]float32
	}
	players := []*player{
		{name: "plain"},
		{name: "RunAhead", ahead: (*Console).RunAhead},
		{name: "save state", ahead: gobRunAhead},
	}
	if noSpriteLimit {
		players = players[:2]
	}
	for _, p := range players {
		p.console = newConsole(t)
		p.console.PPU.NoSpriteLimit = noSpriteLimit
		p.audio = make(chan [2]float32, 4096)
		p.console.SetAudioChannel(p.audio)
		p.console.SetAudioSampleRate(44100)
	}
	plain := players[0].console

	type picture struct {
		who   string
		step  int
		frame uint64 // the frame it should be
		crc   uint32
	}
	var ahead []picture           // pictures shown ahead of the plain console
	frames := map[uint64]uint32{} // the plain console's pictures
	extraSprites, samples := false, 0
	const rounds, tail = 2, 2 // the tail lets the plain console catch up
	for step := range rounds*len(rewindSteps) + tail {
		do := rewindSteps[step%len(rewindSteps)]
		if step >= rounds*len(rewindSteps) {
			do.ahead, do.line = 0, 0
		}
		var state []byte       // the plain console's
		var sound [][2]float32 // and its sound this frame
		for _, p := range players {
			console := p.console
			console.StepFrame()
			if p.ahead == nil {
				frames[console.PPU.Frame] = crc32.ChecksumIEEE(console.Buffer().Pix)
			}
			for do.line != 0 && console.PPU.ScanLine != do.line {
				console.Step()
			}
			extraSprites = extraSprites || console.PPU.extraCount > 0
			switch {
			case p.ahead == nil:
			case do.ahead > 0:
				if err := p.ahead(console, do.ahead); err != nil {
					t.Fatalf("step %d: %s: %v", step, p.name, err)
				}
				ahead = append(ahead, picture{p.name, step, console.PPU.Frame + uint64(do.ahead), crc32.ChecksumIEEE(console.Buffer().Pix)})
			case !bytes.Equal(console.Buffer().Pix, plain.Buffer().Pix):
				t.Fatalf("step %d: %s: the picture differs from the plain console's", step, p.name)
			}
			var s [][2]float32
			for len(p.audio) > 0 {
				s = append(s, <-p.audio)
			}
			if p.ahead == nil {
				state, sound = saveBytes(t, console), s
				samples += len(s)
				continue
			}
			if !bytes.Equal(saveBytes(t, console), state) {
				t.Fatalf("step %d: %s: the state differs from the plain console's", step, p.name)
			}
			if !slices.Equal(s, sound) {
				t.Fatalf("step %d: %s: the sound differs from the plain console's", step, p.name)
			}
		}
	}
	for _, shown := range ahead {
		if crc, ok := frames[shown.frame]; !ok || crc != shown.crc {
			t.Errorf("step %d: %s: the picture shown is not frame %d", shown.step, shown.who, shown.frame)
		}
	}
	if samples == 0 {
		t.Error("no sound samples were produced")
	}
	if noSpriteLimit && !extraSprites {
		t.Error("no line had more than 8 sprites")
	}
	pictures := map[uint32]bool{}
	for _, crc := range frames {
		pictures[crc] = true
	}
	return len(pictures)
}

// TestSnapshotMappers checks what the snapshot relies on to copy a
// mapper: that it is a pointer to a struct holding all its state by
// value. Memory the mapper allocates itself would be shared with the
// copy, and so not rewound by RunAhead.
func TestSnapshotMappers(t *testing.T) {
	shared := map[reflect.Type]bool{
		reflect.TypeFor[*Cartridge](): true, // copied by the snapshot itself
		reflect.TypeFor[*Console]():   true,
	}
	var check func(t *testing.T, path string, typ reflect.Type)
	check = func(t *testing.T, path string, typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Struct:
			for i := range typ.NumField() {
				check(t, path+"."+typ.Field(i).Name, typ.Field(i).Type)
			}
		case reflect.Array:
			check(t, path+"[]", typ.Elem())
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
			if !shared[typ] {
				t.Errorf("%s is a %s: the snapshot (snapshot.go) copies the mapper's struct, not what it points to", path, typ)
			}
		}
	}
	found := 0
	for number := range 256 {
		console := &Console{Cartridge: NewCartridge(make([]byte, 0x8000), make([]byte, 0x2000), byte(number), 0, 0)}
		mapper, err := NewMapper(console)
		if err != nil {
			continue
		}
		found++
		typ := reflect.TypeOf(mapper)
		if typ.Kind() != reflect.Pointer || typ.Elem().Kind() != reflect.Struct {
			t.Errorf("mapper %d is a %s, not a pointer to a struct", number, typ)
			continue
		}
		check(t, typ.Elem().Name(), typ.Elem())
	}
	if found == 0 {
		t.Fatal("no mappers found")
	}
}

// TestSnapshotAllocs checks that rewinding stops allocating once the
// snapshot has its buffers.
func TestSnapshotAllocs(t *testing.T) {
	console, err := NewConsole("testdata/holy_mapperel/M1_P512K_CR8K_S32K.nes")
	if err != nil {
		t.Fatal(err)
	}
	var s snapshot
	s.save(console)
	allocs := testing.AllocsPerRun(10, func() {
		s.save(console)
		s.restore(console)
	})
	if allocs != 0 {
		t.Errorf("a snapshot and back allocates %v times, want 0", allocs)
	}
}

// TestLoadFailure checks that a save state cut short at any point is
// either refused, leaving the console as it was, or loaded whole (as a
// save from before the state after the end marker was added).
func TestLoadFailure(t *testing.T) {
	console, err := NewConsole("testdata/holy_mapperel/M4_P128K_CR8K.nes")
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		console.StepFrame()
	}
	old := saveBytes(t, console)
	for range 30 {
		console.StepFrame()
	}
	now := saveBytes(t, console)
	if bytes.Equal(old, now) {
		t.Fatal("the console's state did not change")
	}
	refused := 0
	for _, cut := range []int{0, 1, 20, 2000, 3000, 20000, len(old) / 2, len(old) - 200, len(old) - 60, len(old) - 1} {
		if console.Load(gob.NewDecoder(bytes.NewReader(old[:cut]))) == nil {
			// loaded: put the console back for the next cut
			if err := console.Load(gob.NewDecoder(bytes.NewReader(now))); err != nil {
				t.Fatal(err)
			}
			continue
		}
		refused++
		if !bytes.Equal(saveBytes(t, console), now) {
			t.Errorf("a save state cut to %d of %d bytes failed to load but changed the console", cut, len(old))
		}
	}
	if refused < 5 {
		t.Errorf("only %d cut save states were refused", refused)
	}
	if err := console.Load(gob.NewDecoder(bytes.NewReader(old))); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saveBytes(t, console), old) {
		t.Error("the whole save state did not load")
	}
}

// TestSaveStateFile checks that SaveState replaces the file whole, and
// that a save that fails leaves the old file alone.
func TestSaveStateFile(t *testing.T) {
	console, err := NewConsole("testdata/holy_mapperel/M0_P32K_CR8K_V.nes")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "save")
	filename := filepath.Join(dir, "state.dat")
	for range 2 {
		console.StepFrame()
		if err := console.SaveState(filename); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, saveBytes(t, console)) {
			t.Fatal("the file is not the console's save state")
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("%d files in the save directory, want 1", len(entries))
	}
	want := saveBytes(t, console)
	console.StepFrame()
	if err := console.LoadState(filename); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saveBytes(t, console), want) {
		t.Error("the file did not load back to the state it was saved from")
	}

	// a directory that can't be written to: the save fails
	if os.Getuid() == 0 {
		return // root can write anyway
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0755)
	console.StepFrame()
	if console.SaveState(filename) == nil {
		t.Error("saving to a read-only directory succeeded")
	}
	if data, _ := os.ReadFile(filename); !bytes.Equal(data, want) {
		t.Error("the failed save changed the file")
	}
}

// TestSaveStateParallel checks that consoles saving to the same file at
// the same time, as two front ends running one game would, all succeed
// and leave one whole save state and nothing else.
func TestSaveStateParallel(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "save", "state.dat")
	var failed atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		console := newAnimatedConsole(t, 0)
		wg.Go(func() {
			for range 50 {
				if console.SaveState(filename) != nil {
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := failed.Load(); n > 0 {
		t.Errorf("%d of 400 saves failed", n)
	}
	if err := newAnimatedConsole(t, 0).LoadState(filename); err != nil {
		t.Errorf("the file left behind does not load: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(filename)); len(entries) != 1 {
		t.Errorf("%d files in the save directory, want 1", len(entries))
	}
}
