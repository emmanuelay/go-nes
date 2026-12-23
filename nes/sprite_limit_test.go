package nes

import "testing"

// TestNoSpriteLimit puts 10 sprites on one scanline: the hardware keeps
// 8 of them, NoSpriteLimit all 10, and the extra ones are drawn.
func TestNoSpriteLimit(t *testing.T) {
	console, err := NewConsole("testdata/instr_test-v5/rom_singles/01-basics.nes")
	if err != nil {
		t.Fatal(err)
	}
	ppu := console.PPU
	for i := 0; i < 64; i++ {
		ppu.oamData[i*4] = 0xF0 // off screen
	}
	for i := 0; i < 10; i++ {
		ppu.oamData[i*4+0] = 100          // y
		ppu.oamData[i*4+3] = byte(i * 20) // x
	}
	ppu.ScanLine = 103
	for _, noLimit := range []bool{false, true} {
		ppu.NoSpriteLimit = noLimit
		ppu.evaluateSprites()
		want := 0
		if noLimit {
			want = 2
		}
		if ppu.spriteCount != 8 || ppu.extraCount != want {
			t.Fatalf("NoSpriteLimit %v: %d sprites + %d extra, want 8 + %d", noLimit, ppu.spriteCount, ppu.extraCount, want)
		}
	}
	// the 10th sprite, at x 180, is drawn from its pattern
	ppu.extraPatterns[1] = 0x11111111
	ppu.buildSpriteLine()
	if got := ppu.spriteLine[180+3]; got != 0x11 {
		t.Fatalf("spriteLine at the 10th sprite = %#x, want 0x11 (colour 1 of a sprite palette)", got)
	}
}
