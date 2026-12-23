package nes

import (
	"encoding/binary"
	"encoding/gob"
	"image"
)

type PPU struct {
	Memory           // memory interface
	console *Console // reference to parent object

	Cycle    int    // 0-340
	ScanLine int    // 0-239 visible, then idle until timing.vblankLine (241, Dendy 291), vblank, and timing.preLine (261, PAL and Dendy 311) pre-render
	Frame    uint64 // frame counter

	// storage variables
	paletteData [32]byte
	oamData     [256]byte
	front       *image.RGBA
	back        *image.RGBA

	// PPU registers
	v uint16 // current vram address (15 bit)
	t uint16 // temporary vram address (15 bit)
	x byte   // fine x scroll (3 bit)
	w byte   // write toggle (1 bit)
	f byte   // even/odd frame flag (1 bit)

	register byte

	// NMI flags
	nmiOccurred bool
	nmiOutput   bool
	nmiPrevious bool
	nmiDelay    byte

	// frame on which each bit of the open bus latch (register) was last
	// driven
	openBusRefresh [8]uint64

	// set when $2002 is read just before vblank starts: that frame's
	// vblank flag and NMI are suppressed
	suppressVBL bool

	// whether rendering was enabled when the odd-frame dot skip is decided
	skipOddDot bool
	timing     *regionTiming

	// dot on which sprite evaluation sets the overflow flag on this
	// scanline, or -1
	overflowDot int

	// background temporary variables
	nameTableByte      byte
	attributeTableByte byte
	lowTileByte        byte
	highTileByte       byte
	tileData           uint64

	// sprite temporary variables
	spriteCount      int
	spritePatterns   [8]uint32
	spritePositions  [8]byte
	spritePriorities [8]byte
	spriteIndexes    [8]byte
	spriteRows       [8]int // row of each found sprite, for the fetches
	spriteLow        byte   // low pattern byte of the sprite being fetched

	// NoSpriteLimit draws every sprite on a scanline, not just the first
	// 8 the hardware can: games then stop flickering when many sprites
	// share a line. Sprites past the 8th go in the extra slots, which
	// are filled without touching the bus (mappers see the same fetches)
	// and aren't part of save states. Sprite overflow is unaffected.
	NoSpriteLimit   bool
	extraCount      int
	extraPatterns   [56]uint32
	extraPositions  [56]byte
	extraPriorities [56]byte

	// busHook, if set, sees the addresses the PPU puts on its address bus
	// that change line A12 (for mappers that watch it, like the MMC3's
	// A12 counter)
	busHook func(address uint16)

	// $2000 PPUCTRL
	flagNameTable       byte // 0: $2000; 1: $2400; 2: $2800; 3: $2C00
	flagIncrement       byte // 0: add 1; 1: add 32
	flagSpriteTable     byte // 0: $0000; 1: $1000; ignored in 8x16 mode
	flagBackgroundTable byte // 0: $0000; 1: $1000
	flagSpriteSize      byte // 0: 8x8; 1: 8x16
	flagMasterSlave     byte // 0: read EXT; 1: write EXT

	// $2001 PPUMASK
	flagGrayscale          byte // 0: color; 1: grayscale
	flagShowLeftBackground byte // 0: hide; 1: show
	flagShowLeftSprites    byte // 0: hide; 1: show
	flagShowBackground     byte // 0: hide; 1: show
	flagShowSprites        byte // 0: hide; 1: show
	flagRedTint            byte // 0: normal; 1: emphasized
	flagGreenTint          byte // 0: normal; 1: emphasized
	flagBlueTint           byte // 0: normal; 1: emphasized

	// $2002 PPUSTATUS
	flagSpriteZeroHit  byte
	flagSpriteOverflow byte

	// $2003 OAMADDR
	oamAddress byte

	// $2007 PPUDATA
	bufferedData byte // for buffered reads

	// The rest is derived from the state above to make rendering a dot
	// cheap. It is not part of save states: Load rebuilds it.

	// colors is the screen colour (from Palette) of each palette entry,
	// as the 4 bytes of an RGBA pixel
	colors [32]uint32

	// spriteLine is what the sprites in the sprite slots show in each
	// column of the line: 0 where they are transparent, or else a
	// palette entry and the sprite* flags of the frontmost sprite. It is
	// rebuilt before use when spriteLineStale is set. The 8 columns past
	// the screen are for sprites that stick out on the right.
	spriteLine      [256 + 8]byte
	spriteLineStale bool

	// busA12 is line A12 of the last address busHook saw, or busUnknown
	busA12 uint16

	// dots counts the PPU dots run since power-on, for mappers that
	// measure time in dots
	dots uint64

	// 2 KiB in the console, plus 2 KiB for four-screen cartridges. It is
	// the last field so that the fields used on every dot are near the
	// start of the PPU, which makes for shorter code.
	nameTableData [4096]byte
}

// busUnknown as busA12 makes busHook see the next address whatever it
// is.
const busUnknown = 0xFFFF

// flags in spriteLine, above the palette entry in bits 0-4
const (
	spriteBehind = 0x20 // behind the background
	spriteZero   = 0x40 // sprite 0
)

// pixelMux is the palette entry a pixel shows, given what the sprites
// (as in spriteLine) and the background put there, with muxZeroHit set
// if it is a sprite 0 hit. It is a table because the branches to work
// it out per pixel are hard to predict where the picture is busy.
var pixelMux [128][16]byte

const muxZeroHit = 0x80

func init() {
	for sprite := range pixelMux {
		for background := range pixelMux[sprite] {
			// the backdrop colour where both are transparent
			color := byte(background)
			if background%4 == 0 {
				color = 0
			}
			if sprite != 0 {
				if color == 0 {
					color = byte(sprite) & 0x1F
				} else {
					if sprite&spriteZero != 0 {
						color |= muxZeroHit
					}
					if sprite&spriteBehind == 0 {
						color = color&muxZeroHit | byte(sprite)&0x1F
					}
				}
			}
			pixelMux[sprite][background] = color
		}
	}
}

// tileRow has the 8 bits of a pattern byte spread out to bit 0 of the 8
// nibbles of a row of pixels, the leftmost pixel in the top nibble.
var tileRow [256]uint32

func init() {
	for b := range tileRow {
		for bit := range 8 {
			tileRow[b] |= uint32(b>>bit&1) << (4 * bit)
		}
	}
}

func NewPPU(console *Console) *PPU {
	ppu := PPU{Memory: NewPPUMemory(console), console: console, timing: &ntscTiming}
	ppu.front = image.NewRGBA(image.Rect(0, 0, 256, 240))
	ppu.back = image.NewRGBA(image.Rect(0, 0, 256, 240))
	ppu.updateColors()
	ppu.Reset()
	return &ppu
}

func (ppu *PPU) Save(encoder *gob.Encoder) error {
	encoder.Encode(ppu.Cycle)
	encoder.Encode(ppu.ScanLine)
	encoder.Encode(ppu.Frame)
	encoder.Encode(ppu.paletteData)
	encoder.Encode(ppu.nameTableData)
	encoder.Encode(ppu.oamData)
	encoder.Encode(ppu.v)
	encoder.Encode(ppu.t)
	encoder.Encode(ppu.x)
	encoder.Encode(ppu.w)
	encoder.Encode(ppu.f)
	encoder.Encode(ppu.register)
	encoder.Encode(ppu.openBusRefresh)
	encoder.Encode(ppu.nmiOccurred)
	encoder.Encode(ppu.nmiOutput)
	encoder.Encode(ppu.nmiPrevious)
	encoder.Encode(ppu.nmiDelay)
	encoder.Encode(ppu.suppressVBL)
	encoder.Encode(ppu.skipOddDot)
	encoder.Encode(ppu.overflowDot)
	encoder.Encode(ppu.nameTableByte)
	encoder.Encode(ppu.attributeTableByte)
	encoder.Encode(ppu.lowTileByte)
	encoder.Encode(ppu.highTileByte)
	encoder.Encode(ppu.tileData)
	encoder.Encode(ppu.spriteCount)
	encoder.Encode(ppu.spritePatterns)
	encoder.Encode(ppu.spritePositions)
	encoder.Encode(ppu.spritePriorities)
	encoder.Encode(ppu.spriteIndexes)
	encoder.Encode(ppu.flagNameTable)
	encoder.Encode(ppu.flagIncrement)
	encoder.Encode(ppu.flagSpriteTable)
	encoder.Encode(ppu.flagBackgroundTable)
	encoder.Encode(ppu.flagSpriteSize)
	encoder.Encode(ppu.flagMasterSlave)
	encoder.Encode(ppu.flagGrayscale)
	encoder.Encode(ppu.flagShowLeftBackground)
	encoder.Encode(ppu.flagShowLeftSprites)
	encoder.Encode(ppu.flagShowBackground)
	encoder.Encode(ppu.flagShowSprites)
	encoder.Encode(ppu.flagRedTint)
	encoder.Encode(ppu.flagGreenTint)
	encoder.Encode(ppu.flagBlueTint)
	encoder.Encode(ppu.flagSpriteZeroHit)
	encoder.Encode(ppu.flagSpriteOverflow)
	encoder.Encode(ppu.oamAddress)
	encoder.Encode(ppu.bufferedData)
	return nil
}

func (ppu *PPU) Load(decoder *gob.Decoder) error {
	decoder.Decode(&ppu.Cycle)
	decoder.Decode(&ppu.ScanLine)
	decoder.Decode(&ppu.Frame)
	decoder.Decode(&ppu.paletteData)
	decoder.Decode(&ppu.nameTableData)
	decoder.Decode(&ppu.oamData)
	decoder.Decode(&ppu.v)
	decoder.Decode(&ppu.t)
	decoder.Decode(&ppu.x)
	decoder.Decode(&ppu.w)
	decoder.Decode(&ppu.f)
	decoder.Decode(&ppu.register)
	decoder.Decode(&ppu.openBusRefresh)
	decoder.Decode(&ppu.nmiOccurred)
	decoder.Decode(&ppu.nmiOutput)
	decoder.Decode(&ppu.nmiPrevious)
	decoder.Decode(&ppu.nmiDelay)
	decoder.Decode(&ppu.suppressVBL)
	decoder.Decode(&ppu.skipOddDot)
	decoder.Decode(&ppu.overflowDot)
	decoder.Decode(&ppu.nameTableByte)
	decoder.Decode(&ppu.attributeTableByte)
	decoder.Decode(&ppu.lowTileByte)
	decoder.Decode(&ppu.highTileByte)
	decoder.Decode(&ppu.tileData)
	decoder.Decode(&ppu.spriteCount)
	decoder.Decode(&ppu.spritePatterns)
	decoder.Decode(&ppu.spritePositions)
	decoder.Decode(&ppu.spritePriorities)
	decoder.Decode(&ppu.spriteIndexes)
	decoder.Decode(&ppu.flagNameTable)
	decoder.Decode(&ppu.flagIncrement)
	decoder.Decode(&ppu.flagSpriteTable)
	decoder.Decode(&ppu.flagBackgroundTable)
	decoder.Decode(&ppu.flagSpriteSize)
	decoder.Decode(&ppu.flagMasterSlave)
	decoder.Decode(&ppu.flagGrayscale)
	decoder.Decode(&ppu.flagShowLeftBackground)
	decoder.Decode(&ppu.flagShowLeftSprites)
	decoder.Decode(&ppu.flagShowBackground)
	decoder.Decode(&ppu.flagShowSprites)
	decoder.Decode(&ppu.flagRedTint)
	decoder.Decode(&ppu.flagGreenTint)
	decoder.Decode(&ppu.flagBlueTint)
	decoder.Decode(&ppu.flagSpriteZeroHit)
	decoder.Decode(&ppu.flagSpriteOverflow)
	decoder.Decode(&ppu.oamAddress)
	decoder.Decode(&ppu.bufferedData)
	ppu.updateColors()
	ppu.spriteLineStale = true
	ppu.busA12 = busUnknown
	return nil
}

func (ppu *PPU) Reset() {
	ppu.Cycle = 340
	ppu.ScanLine = 240
	ppu.Frame = 0
	ppu.writeControl(0)
	ppu.writeMask(0)
	ppu.writeOAMAddress(0)
}

func (ppu *PPU) readPalette(address uint16) byte {
	if address >= 16 && address%4 == 0 {
		address -= 16
	}
	return ppu.paletteData[address]
}

func (ppu *PPU) writePalette(address uint16, value byte) {
	if address >= 16 && address%4 == 0 {
		address -= 16
	}
	ppu.paletteData[address] = value
	ppu.updateColors()
}

// updateColors recomputes colors from the palette. Palette writes are
// rare (a few dozen per frame at most) next to the pixels that look it
// up.
func (ppu *PPU) updateColors() {
	for i := range ppu.colors {
		c := Palette[ppu.readPalette(uint16(i))%64]
		ppu.colors[i] = uint32(c.R) | uint32(c.G)<<8 | uint32(c.B)<<16 | uint32(c.A)<<24
	}
}

// The PPU's data bus to the CPU keeps the last value driven on it (the
// "open bus" latch). Reading a write-only register returns it. Each bit
// decays to 0 if not refreshed for about 600 ms.
const openBusDecayFrames = 36

// setOpenBus drives the bits in mask of the open bus latch to value and
// refreshes their decay timers.
func (ppu *PPU) setOpenBus(value, mask byte) {
	ppu.register = ppu.register&^mask | value&mask
	for bit := range 8 {
		if mask&(1<<bit) != 0 {
			ppu.openBusRefresh[bit] = ppu.Frame
		}
	}
}

// openBus returns the latch after applying decay.
func (ppu *PPU) openBus() byte {
	for bit := range 8 {
		if ppu.Frame-ppu.openBusRefresh[bit] > openBusDecayFrames {
			ppu.register &^= 1 << bit
		}
	}
	return ppu.register
}

func (ppu *PPU) readRegister(address uint16) byte {
	switch address {
	case 0x2002:
		// status in bits 7-5, open bus in bits 4-0
		value := ppu.readStatus()&0xE0 | ppu.openBus()&0x1F
		ppu.setOpenBus(value, 0xE0)
		return value
	case 0x2004:
		value := ppu.readOAMData()
		ppu.setOpenBus(value, 0xFF)
		return value
	case 0x2007:
		if ppu.v%0x4000 >= 0x3F00 {
			// palette reads drive only the low 6 bits
			value := ppu.readData()&0x3F | ppu.openBus()&0xC0
			ppu.setOpenBus(value, 0x3F)
			return value
		}
		value := ppu.readData()
		ppu.setOpenBus(value, 0xFF)
		return value
	case 0x4014:
		return 0
	}
	// write-only registers
	return ppu.openBus()
}

func (ppu *PPU) writeRegister(address uint16, value byte) {
	ppu.setOpenBus(value, 0xFF)
	switch address {
	case 0x2000:
		ppu.writeControl(value)
	case 0x2001:
		ppu.writeMask(value)
	case 0x2003:
		ppu.writeOAMAddress(value)
	case 0x2004:
		ppu.writeOAMData(value)
	case 0x2005:
		ppu.writeScroll(value)
	case 0x2006:
		ppu.writeAddress(value)
	case 0x2007:
		ppu.writeData(value)
	}
}

// $2000: PPUCTRL
func (ppu *PPU) writeControl(value byte) {
	ppu.flagNameTable = (value >> 0) & 3
	ppu.flagIncrement = (value >> 2) & 1
	ppu.flagSpriteTable = (value >> 3) & 1
	ppu.flagBackgroundTable = (value >> 4) & 1
	ppu.flagSpriteSize = (value >> 5) & 1
	ppu.flagMasterSlave = (value >> 6) & 1
	ppu.nmiOutput = (value>>7)&1 == 1
	ppu.nmiChange()
	// t: ....BA.. ........ = d: ......BA
	ppu.t = (ppu.t & 0xF3FF) | ((uint16(value) & 0x03) << 10)
}

// $2001: PPUMASK
func (ppu *PPU) writeMask(value byte) {
	ppu.flagGrayscale = (value >> 0) & 1
	ppu.flagShowLeftBackground = (value >> 1) & 1
	ppu.flagShowLeftSprites = (value >> 2) & 1
	ppu.flagShowBackground = (value >> 3) & 1
	ppu.flagShowSprites = (value >> 4) & 1
	ppu.flagRedTint = (value >> 5) & 1
	ppu.flagGreenTint = (value >> 6) & 1
	ppu.flagBlueTint = (value >> 7) & 1
}

// $2002: PPUSTATUS
func (ppu *PPU) readStatus() byte {
	var result byte
	result |= ppu.flagSpriteOverflow << 5
	result |= ppu.flagSpriteZeroHit << 6
	if ppu.nmiOccurred {
		result |= 1 << 7
	}
	// reading $2002 right around the start of vblank races with the flag
	// being set: one dot before, the flag reads clear and is never set
	// this frame; on the dot it is set or the next, it reads set but no
	// NMI happens
	if ppu.ScanLine == ppu.timing.vblankLine {
		switch ppu.Cycle {
		case 0:
			ppu.suppressVBL = true
		case 1, 2:
			ppu.nmiDelay = 0
		}
	}
	ppu.nmiOccurred = false
	ppu.nmiChange()
	// w:                   = 0
	ppu.w = 0
	return result
}

// $2003: OAMADDR
func (ppu *PPU) writeOAMAddress(value byte) {
	ppu.oamAddress = value
}

// $2004: OAMDATA (read)
func (ppu *PPU) readOAMData() byte {
	data := ppu.oamData[ppu.oamAddress]
	if (ppu.oamAddress & 0x03) == 0x02 {
		data = data & 0xE3
	}
	return data
}

// $2004: OAMDATA (write)
func (ppu *PPU) writeOAMData(value byte) {
	ppu.oamData[ppu.oamAddress] = value
	ppu.oamAddress++
}

// $2005: PPUSCROLL
func (ppu *PPU) writeScroll(value byte) {
	if ppu.w == 0 {
		// t: ........ ...HGFED = d: HGFED...
		// x:               CBA = d: .....CBA
		// w:                   = 1
		ppu.t = (ppu.t & 0xFFE0) | (uint16(value) >> 3)
		ppu.x = value & 0x07
		ppu.w = 1
	} else {
		// t: .CBA..HG FED..... = d: HGFEDCBA
		// w:                   = 0
		ppu.t = (ppu.t & 0x8FFF) | ((uint16(value) & 0x07) << 12)
		ppu.t = (ppu.t & 0xFC1F) | ((uint16(value) & 0xF8) << 2)
		ppu.w = 0
	}
}

// $2006: PPUADDR
func (ppu *PPU) writeAddress(value byte) {
	if ppu.w == 0 {
		// t: ..FEDCBA ........ = d: ..FEDCBA
		// t: .X...... ........ = 0
		// w:                   = 1
		ppu.t = (ppu.t & 0x80FF) | ((uint16(value) & 0x3F) << 8)
		ppu.w = 1
	} else {
		// t: ........ HGFEDCBA = d: HGFEDCBA
		// v                    = t
		// w:                   = 0
		ppu.t = (ppu.t & 0xFF00) | uint16(value)
		ppu.v = ppu.t
		ppu.w = 0
		ppu.idleAddress()
	}
}

// $2007: PPUDATA (read)
func (ppu *PPU) readData() byte {
	value := ppu.Read(ppu.v)
	// emulate buffered reads
	if ppu.v%0x4000 < 0x3F00 {
		buffered := ppu.bufferedData
		ppu.bufferedData = value
		value = buffered
	} else {
		ppu.bufferedData = ppu.Read(ppu.v - 0x1000)
	}
	// increment address
	if ppu.flagIncrement == 0 {
		ppu.v += 1
	} else {
		ppu.v += 32
	}
	ppu.idleAddress()
	return value
}

// $2007: PPUDATA (write)
func (ppu *PPU) writeData(value byte) {
	ppu.Write(ppu.v, value)
	if ppu.flagIncrement == 0 {
		ppu.v += 1
	} else {
		ppu.v += 32
	}
	ppu.idleAddress()
}

// idleAddress puts v on the address bus, as the PPU does outside
// rendering after v changes through $2006 or $2007.
func (ppu *PPU) idleAddress() {
	rendering := ppu.flagShowBackground != 0 || ppu.flagShowSprites != 0
	if rendering && (ppu.ScanLine < 240 || ppu.ScanLine == ppu.timing.preLine) {
		return
	}
	ppu.putAddress(ppu.v & 0x3FFF)
}

// putAddress puts an address on the PPU's address bus. Mappers that
// watch the bus only look at A12, and most addresses leave it as it
// was: busHook is not called for those.
func (ppu *PPU) putAddress(address uint16) {
	if ppu.busHook != nil && address&0x1000 != ppu.busA12 {
		ppu.busA12 = address & 0x1000
		ppu.busHook(address)
	}
}

// $4014: OAMDMA
// NTSC Timing Helper Functions

func (ppu *PPU) incrementX() {
	// increment hori(v)
	// if coarse X == 31
	if ppu.v&0x001F == 31 {
		// coarse X = 0
		ppu.v &= 0xFFE0
		// switch horizontal nametable
		ppu.v ^= 0x0400
	} else {
		// increment coarse X
		ppu.v++
	}
}

func (ppu *PPU) incrementY() {
	// increment vert(v)
	// if fine Y < 7
	if ppu.v&0x7000 != 0x7000 {
		// increment fine Y
		ppu.v += 0x1000
	} else {
		// fine Y = 0
		ppu.v &= 0x8FFF
		// let y = coarse Y
		y := (ppu.v & 0x03E0) >> 5
		if y == 29 {
			// coarse Y = 0
			y = 0
			// switch vertical nametable
			ppu.v ^= 0x0800
		} else if y == 31 {
			// coarse Y = 0, nametable not switched
			y = 0
		} else {
			// increment coarse Y
			y++
		}
		// put coarse Y back into v
		ppu.v = (ppu.v & 0xFC1F) | (y << 5)
	}
}

func (ppu *PPU) copyX() {
	// hori(v) = hori(t)
	// v: .....F.. ...EDCBA = t: .....F.. ...EDCBA
	ppu.v = (ppu.v & 0xFBE0) | (ppu.t & 0x041F)
}

func (ppu *PPU) copyY() {
	// vert(v) = vert(t)
	// v: .IHGF.ED CBA..... = t: .IHGF.ED CBA.....
	ppu.v = (ppu.v & 0x841F) | (ppu.t & 0x7BE0)
}

func (ppu *PPU) nmiChange() {
	nmi := ppu.nmiOutput && ppu.nmiOccurred
	if nmi && !ppu.nmiPrevious {
		ppu.nmiDelay = nmiDelayDots
	}
	ppu.nmiPrevious = nmi
}

func (ppu *PPU) setVerticalBlank() {
	ppu.front, ppu.back = ppu.back, ppu.front
	if ppu.suppressVBL {
		ppu.suppressVBL = false
		return
	}
	ppu.nmiOccurred = true
	ppu.nmiChange()
}

func (ppu *PPU) clearVerticalBlank() {
	ppu.nmiOccurred = false
	ppu.nmiChange()
}

// tileAddress returns the address of the low pattern byte of the row of
// the fetched tile that v points to.
func (ppu *PPU) tileAddress() uint16 {
	fineY := (ppu.v >> 12) & 7
	table := ppu.flagBackgroundTable
	tile := ppu.nameTableByte
	return 0x1000*uint16(table) + uint16(tile)*16 + fineY
}

// storeTileData puts the fetched tile row in the low half of tileData:
// per pixel, the attribute bits above the two pattern bits.
func (ppu *PPU) storeTileData() {
	data := uint32(ppu.attributeTableByte)*0x11111111 |
		tileRow[ppu.lowTileByte] | tileRow[ppu.highTileByte]<<1
	// the pattern bytes are used up; a store without new fetches (when
	// rendering is turned on in the middle of a tile) gets blank ones
	ppu.lowTileByte = 0
	ppu.highTileByte = 0
	ppu.tileData |= uint64(data)
}

// backgroundPixel returns the pixel the shift registers put out: the one
// that fine X selects of the 8 in the top half of tileData.
func (ppu *PPU) backgroundPixel() byte {
	return byte(ppu.tileData>>(60-4*(ppu.x&7))) & 0x0F
}

// buildSpriteLine fills in spriteLine from the sprite slots. Where
// sprites overlap, the first one with an opaque pixel wins.
func (ppu *PPU) buildSpriteLine() {
	ppu.spriteLine = [len(ppu.spriteLine)]byte{}
	for i := 0; i < ppu.spriteCount; i++ {
		var flags byte
		if ppu.spritePriorities[i] != 0 {
			flags |= spriteBehind
		}
		if ppu.spriteIndexes[i] == 0 {
			flags |= spriteZero
		}
		ppu.drawSprite(ppu.spritePositions[i], ppu.spritePatterns[i], flags)
	}
	for i := 0; i < ppu.extraCount; i++ {
		var flags byte
		if ppu.extraPriorities[i] != 0 {
			flags |= spriteBehind
		}
		ppu.drawSprite(ppu.extraPositions[i], ppu.extraPatterns[i], flags)
	}
	ppu.spriteLineStale = false
}

// drawSprite puts the opaque pixels of a sprite row at column x in
// spriteLine, where no earlier sprite is.
func (ppu *PPU) drawSprite(x byte, pattern uint32, flags byte) {
	line := ppu.spriteLine[x : int(x)+8]
	for i := range line {
		color := byte(pattern>>(28-4*i)) & 0x0F
		if color%4 != 0 && line[i] == 0 {
			line[i] = 0x10 | color | flags
		}
	}
}

// renderBackdrop outputs the pixel of a dot on which rendering is
// disabled: the backdrop colour, or the palette entry v points to if it
// is in $3F00-$3FFF.
func (ppu *PPU) renderBackdrop() {
	var color uint16
	if v := ppu.v & 0x3FFF; v >= 0x3F00 {
		color = v % 32
	}
	ppu.setPixel(ppu.Cycle-1, ppu.ScanLine, ppu.colors[color])
}

// setPixel sets a pixel of the frame being drawn.
func (ppu *PPU) setPixel(x, y int, color uint32) {
	i := (y*256 + x) * 4
	binary.LittleEndian.PutUint32(ppu.back.Pix[i:i+4], color)
}

// spriteAddress returns the address of the low pattern byte of the given
// row of a sprite.
func (ppu *PPU) spriteAddress(tile, attributes byte, row int) uint16 {
	var address uint16
	if ppu.flagSpriteSize == 0 {
		if attributes&0x80 == 0x80 {
			row = 7 - row
		}
		table := ppu.flagSpriteTable
		address = 0x1000*uint16(table) + uint16(tile)*16 + uint16(row)
	} else {
		if attributes&0x80 == 0x80 {
			row = 15 - row
		}
		table := tile & 1
		tile &= 0xFE
		if row > 7 {
			tile++
			row -= 8
		}
		address = 0x1000*uint16(table) + uint16(tile)*16 + uint16(row)
	}
	return address
}

// fetchSprite does the PPU's sprite fetches for the next line on dots
// 257-320: for each of the 8 slots two (garbage) nametable reads and the
// two pattern bytes. Empty slots fetch tile $FF.
func (ppu *PPU) fetchSprite() {
	dot := uint(ppu.Cycle - 257)
	switch phase := dot % 8; phase {
	case 0, 2:
		ppu.read(0x2000 | ppu.v&0x0FFF)
	case 4, 6:
		slot := int(dot / 8)
		tile, attributes, row := byte(0xFF), byte(0), 0
		if slot < ppu.spriteCount {
			i := int(ppu.spriteIndexes[slot])
			tile = ppu.oamData[i*4+1]
			attributes = ppu.oamData[i*4+2]
			row = ppu.spriteRows[slot]
		}
		address := ppu.spriteAddress(tile, attributes, row)
		if phase == 4 {
			ppu.spriteLow = ppu.read(address)
			break
		}
		high := ppu.read(address + 8)
		if slot < ppu.spriteCount {
			ppu.spritePatterns[slot] = spritePattern(attributes, ppu.spriteLow, high)
			ppu.spriteLineStale = true
		}
	}
}

// spritePattern returns a sprite row's 8 pixels as 4-bit colours.
func spritePattern(attributes, lowTileByte, highTileByte byte) uint32 {
	a := (attributes & 3) << 2
	var data uint32
	for i := 0; i < 8; i++ {
		var p1, p2 byte
		if attributes&0x40 == 0x40 {
			p1 = (lowTileByte & 1) << 0
			p2 = (highTileByte & 1) << 1
			lowTileByte >>= 1
			highTileByte >>= 1
		} else {
			p1 = (lowTileByte & 0x80) >> 7
			p2 = (highTileByte & 0x80) >> 6
			lowTileByte <<= 1
			highTileByte <<= 1
		}
		data <<= 4
		data |= uint32(a | p1 | p2)
	}
	return data
}

// peekCHR reads pattern memory without the effects a fetch can have on
// the mapper (MMC2 latches, MMC5 fetch tracking, A12 watchers).
func (ppu *PPU) peekCHR(address uint16) byte {
	if p, ok := ppu.console.Mapper.(chrPeeker); ok {
		return p.peekCHR(address)
	}
	return ppu.console.Mapper.Read(address)
}

func (ppu *PPU) evaluateSprites() {
	var h int
	if ppu.flagSpriteSize == 0 {
		h = 8
	} else {
		h = 16
	}
	count := 0
	ppu.extraCount = 0
	for i := 0; i < 64; i++ {
		y := ppu.oamData[i*4+0]
		a := ppu.oamData[i*4+2]
		x := ppu.oamData[i*4+3]
		row := ppu.ScanLine - int(y)
		if row < 0 || row >= h {
			continue
		}
		if count < 8 {
			ppu.spriteRows[count] = row
			ppu.spritePositions[count] = x
			ppu.spritePriorities[count] = (a >> 5) & 1
			ppu.spriteIndexes[count] = byte(i)
		} else if ppu.NoSpriteLimit {
			j := ppu.extraCount
			ppu.extraPositions[j] = x
			ppu.extraPriorities[j] = (a >> 5) & 1
			address := ppu.spriteAddress(ppu.oamData[i*4+1], a, row)
			ppu.extraPatterns[j] = spritePattern(a, ppu.peekCHR(address), ppu.peekCHR(address+8))
			ppu.extraCount++
		}
		count++
	}
	if count > 8 {
		count = 8
	}
	ppu.spriteCount = count
	ppu.spriteLineStale = true
}

// clearSprites empties the sprite slots.
func (ppu *PPU) clearSprites() {
	ppu.spriteCount = 0
	ppu.extraCount = 0
	ppu.spriteLineStale = true
}

// overflowScanDot emulates the hardware's sprite evaluation over dots
// 65-256 and returns the dot on which it sets the sprite overflow flag,
// or -1. The flag becomes visible one dot after the scan's comparison
// (tuned against sprite_overflow_tests/3.Timing, which passes for a
// window of 6 dots; this is its middle). Checking a sprite's Y byte takes 2 dots, copying an in-range
// sprite 8. After 8 sprites are found the hardware keeps scanning for
// overflow but, due to a bug, increments both the sprite index n and the
// byte index m, so it compares other bytes as if they were Y coordinates.
func (ppu *PPU) overflowScanDot() int {
	h := 8
	if ppu.flagSpriteSize != 0 {
		h = 16
	}
	inRange := func(y byte) bool {
		row := ppu.ScanLine - int(y)
		return row >= 0 && row < h
	}
	dot := 66
	found := 0
	n := 0
	for ; n < 64 && found < 8; n++ {
		if inRange(ppu.oamData[n*4]) {
			found++
			dot += 8
		} else {
			dot += 2
		}
	}
	m := 0
	for ; n < 64; n++ {
		if inRange(ppu.oamData[n*4+m]) {
			return dot
		}
		m = (m + 1) & 3 // the bug: m advances along with n
		dot += 2
	}
	return -1
}

// tick updates Cycle, ScanLine and Frame counters
func (ppu *PPU) tick() {
	// most dots only move on to the next: no NMI is on its way and the
	// end of the line is not near
	if ppu.nmiDelay == 0 && ppu.Cycle < skipCheckDot {
		ppu.Cycle++
		return
	}
	ppu.tickSlow()
}

func (ppu *PPU) tickSlow() {
	if ppu.nmiDelay > 0 {
		ppu.nmiDelay--
		if ppu.nmiDelay == 0 && ppu.nmiOutput && ppu.nmiOccurred {
			ppu.console.CPU.triggerNMI()
		}
	}

	if ppu.ScanLine == ppu.timing.preLine && ppu.Cycle == skipCheckDot && ppu.timing.oddFrameSkip {
		ppu.skipOddDot = ppu.flagShowBackground != 0 || ppu.flagShowSprites != 0
	}
	if ppu.skipOddDot {
		if ppu.f == 1 && ppu.ScanLine == ppu.timing.preLine && ppu.Cycle == 339 {
			ppu.Cycle = 0
			ppu.ScanLine = 0
			ppu.Frame++
			ppu.f ^= 1
			return
		}
	}
	ppu.Cycle++
	if ppu.Cycle > 340 {
		ppu.Cycle = 0
		ppu.ScanLine++
		if ppu.ScanLine > ppu.timing.preLine {
			ppu.ScanLine = 0
			ppu.Frame++
			ppu.f ^= 1
		}
	}
}

// Step executes a single PPU cycle
func (ppu *PPU) Step() {
	ppu.tick()

	cycle := ppu.Cycle
	line := ppu.ScanLine
	renderingEnabled := ppu.flagShowBackground|ppu.flagShowSprites != 0
	visibleLine := line < 240

	if cycle == 1 {
		ppu.overflowDot = -1
	}

	// What a dot does depends on the line and on the part of the line it
	// is in: the first case that applies. Most dots are of the last
	// kind, which is why it is written out here: with the pixel and the
	// fetches in functions of their own, the whole emulator is several
	// percent slower.
	switch {
	case !visibleLine && line != ppu.timing.preLine:
		// post-render line and vertical blank: nothing is fetched or
		// drawn
		if renderingEnabled && cycle == 257 {
			ppu.clearSprites()
		}

	case !renderingEnabled:
		if visibleLine && cycle >= 1 && cycle <= 256 {
			ppu.renderBackdrop()
		}

	case cycle == 0:
		// idle

	case cycle > 336:
		if cycle == 337 || cycle == 339 {
			ppu.read(0x2000 | ppu.v&0x0FFF) // unused nametable fetches
		}

	case cycle > 256 && cycle <= 320:
		// the sprites of the next line
		if cycle == 257 {
			ppu.copyX()
			if visibleLine {
				ppu.evaluateSprites()
			} else {
				ppu.clearSprites()
			}
		}
		if !visibleLine && cycle >= 280 && cycle <= 304 {
			ppu.copyY()
		}
		if cycle&1 != 0 { // the even dots fetch nothing
			ppu.fetchSprite()
		}

	default:
		// dots 1-256 draw a pixel and fetch the background 2 tiles
		// further on; dots 321-336 fetch the first 2 tiles of the next
		// line
		if visibleLine && cycle <= 256 {
			// the background and sprite pixels, 0 if transparent
			x := cycle - 1
			var background, sprite byte
			if ppu.flagShowBackground != 0 {
				background = ppu.backgroundPixel()
			}
			if ppu.flagShowSprites != 0 {
				if ppu.spriteLineStale {
					ppu.buildSpriteLine()
				}
				sprite = ppu.spriteLine[x]
			}
			if x < 8 {
				if ppu.flagShowLeftBackground == 0 {
					background = 0
				}
				if ppu.flagShowLeftSprites == 0 {
					sprite = 0
				}
			}
			mux := pixelMux[sprite&0x7F][background&0x0F]
			if mux&muxZeroHit != 0 && x < 255 {
				ppu.flagSpriteZeroHit = 1
			}
			ppu.setPixel(x, line, ppu.colors[mux&0x1F])

			// sprite overflow; overflowDot is always one of these dots
			// (overflowScanDot returns -1 or a dot from 66 to 240)
			if cycle == 65 {
				ppu.overflowDot = ppu.overflowScanDot()
			}
			if cycle == ppu.overflowDot {
				ppu.flagSpriteOverflow = 1
			}
		}

		// the shift registers move on, odd dots fetch a byte and every
		// 8th dot loads the fetched tile into the shift registers
		ppu.tileData <<= 4
		v := ppu.v
		switch cycle & 7 {
		case 1:
			ppu.nameTableByte = ppu.read(0x2000 | (v & 0x0FFF))
		case 3:
			address := 0x23C0 | (v & 0x0C00) | ((v >> 4) & 0x38) | ((v >> 2) & 0x07)
			shift := ((v >> 4) & 4) | (v & 2)
			ppu.attributeTableByte = ((ppu.read(address) >> shift) & 3) << 2
		case 5:
			ppu.lowTileByte = ppu.read(ppu.tileAddress())
		case 7:
			ppu.highTileByte = ppu.read(ppu.tileAddress() + 8)
		case 0:
			ppu.storeTileData()
			ppu.incrementX()
		}
		if cycle == 256 {
			ppu.incrementY()
		}
	}

	// vblank logic
	if cycle == 1 {
		if line == ppu.timing.vblankLine {
			ppu.setVerticalBlank()
		} else if line == ppu.timing.preLine {
			ppu.clearVerticalBlank()
			ppu.flagSpriteZeroHit = 0
			ppu.flagSpriteOverflow = 0
		}
	}
	ppu.dots++
}

const (
	// skipCheckDot is the pre-render line dot on which the PPU decides
	// whether rendering is enabled for the odd-frame dot skip.
	skipCheckDot = 337
)

// nmiDelayDots is how many PPU dots pass between the NMI condition
// becoming true and the CPU being signalled.
const nmiDelayDots = 2
