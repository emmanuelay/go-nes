package nes

import "reflect"

// snapshot is a copy in memory of everything that changes while the
// console runs. RunAhead rewinds to one every frame, which a save state
// is too slow for: encoding it copies the ROM and allocates.
//
// The console, CPU, APU, PPU, cartridge and mapper structs are copied
// whole, so a field added to one of them is covered without being listed
// here. What they point to is not copied: the ROM does not change while
// the console runs (only a save state of another game replaces it), the
// memory that does (RAM, PRG RAM, CHR RAM) has its own copy below, and so
// do the pixels of the frame being drawn. Anything else that changes
// must be held by value in those structs.
//
// The buffers are reused, so taking a snapshot of the same console again
// does not allocate.
type snapshot struct {
	console     Console
	cpu         CPU
	apu         APU
	ppu         PPU
	cartridge   Cartridge
	controllers [2]controllerState
	mapper      Mapper // a copy of the mapper's struct, of the same type
	ram         []byte
	sram        []byte
	chr         []byte // CHR RAM only
	pix         []byte // the back buffer's lines drawn so far
}

// save copies the console's state to s.
func (s *snapshot) save(console *Console) {
	cartridge := console.Cartridge
	s.console = *console
	s.cpu = *console.CPU
	s.apu = *console.APU
	s.ppu = *console.PPU
	s.cartridge = *cartridge
	// the buttons held are the player's, not the console's
	s.controllers = [2]controllerState{console.Controller1.state(), console.Controller2.state()}
	if s.mapper == nil {
		s.mapper = reflect.New(reflect.TypeOf(console.Mapper).Elem()).Interface().(Mapper)
	}
	copyMapper(s.mapper, console.Mapper)
	s.ram = append(s.ram[:0], console.RAM...)
	s.sram = append(s.sram[:0], cartridge.SRAM...)
	s.chr = s.chr[:0]
	if cartridge.CHRRAM {
		s.chr = append(s.chr, cartridge.CHR...)
	}
	s.pix = append(s.pix[:0], drawnLines(console.PPU)...)
}

// restore puts the console back as it was when s was saved, except that
// Buffer keeps the picture it has now: the last frame finished since.
func (s *snapshot) restore(console *Console) {
	shown := console.Buffer()
	*console = s.console
	*console.CPU = s.cpu
	*console.APU = s.apu
	*console.PPU = s.ppu
	*console.Cartridge = s.cartridge
	console.Controller1.setState(s.controllers[0])
	console.Controller2.setState(s.controllers[1])
	copyMapper(console.Mapper, s.mapper)
	// memory is copied in place: the slices keep their identity for
	// whoever holds them
	copy(console.RAM, s.ram)
	copy(console.Cartridge.SRAM, s.sram)
	copy(console.Cartridge.CHR, s.chr)
	// the PPU has its two buffers the way round they were. After an odd
	// number of frames that makes the picture to show the back buffer:
	// copy it rather than swap them, for the PPU may hold more than one
	// reference to each
	if front := console.Buffer(); front != shown {
		copy(front.Pix, shown.Pix)
	}
	copy(drawnLines(console.PPU), s.pix)
}

// copyMapper copies the struct src points to over the one dst points to;
// both are mappers of the same type. Mappers keep their registers by
// value (TestSnapshotMappers checks that), so this copies their state.
func copyMapper(dst, src Mapper) {
	reflect.ValueOf(dst).Elem().Set(reflect.ValueOf(src).Elem())
}

// drawnLines returns the part of the back buffer with the lines of the
// unfinished frame drawn so far: all that matters of it, for the lines
// below are drawn before they are shown. After the last visible line
// that is all of it, as the frame may still be waiting to be shown.
func drawnLines(ppu *PPU) []byte {
	lines := ppu.ScanLine + 1
	if lines > 240 {
		lines = 240
	}
	return ppu.back.Pix[:lines*ppu.back.Stride]
}
