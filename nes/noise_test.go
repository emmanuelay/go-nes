package nes

import "testing"

// TestNoisePeriod checks that the noise shift register clocks every P CPU
// cycles, P from the period table (NESdev wiki, APU Noise): in short mode
// its 93-step sequence then repeats every 93 * P cycles.
func TestNoisePeriod(t *testing.T) {
	for _, index := range []byte{0, 4, 9, 15} {
		c := loadROM(t, cartImage(0))
		cpuWrite(c, 0x4015, 0x08)
		cpuWrite(c, 0x400E, 0x80|index) // short mode
		n := &c.APU.noise
		step := func() {
			c.APU.Step()
			c.APU.syncTimers()
		}
		for range 100000 { // settle into the 93-step loop
			step()
		}
		for n.timerValue != n.timerPeriod-1 { // just after a shift
			step()
		}
		start := n.shiftRegister
		cycles := 0
		for {
			step()
			cycles++
			if n.shiftRegister == start && n.timerValue == n.timerPeriod-1 {
				break
			}
		}
		if want := 93 * int(noiseTable[index]); cycles != want {
			t.Errorf("period $%X: the sequence repeats every %d cycles, want %d", index, cycles, want)
		}
	}
}
