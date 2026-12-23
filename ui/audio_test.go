package ui

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func TestAudioRead(t *testing.T) {
	a := NewAudio()
	p := make([]byte, 8*audioBytesPerSamp)

	// nothing has played yet: silence, so the player does not keep asking
	if n, _ := a.Read(p); n != len(p) {
		t.Errorf("idle: read %d bytes, want %d of silence", n, len(p))
	}

	// short of samples, it returns what there is and no silence
	a.Write([][2]float32{{1, -1}, {2, -2}, {3, -3}})
	if n, _ := a.Read(p); n != 3*audioBytesPerSamp {
		t.Errorf("read %d bytes, want 3 samples", n)
	}
	if v := math.Float32frombits(binary.LittleEndian.Uint32(p[2*audioBytesPerSamp:])); v != 3 {
		t.Errorf("third left sample is %v, want 3", v)
	}
	if v := math.Float32frombits(binary.LittleEndian.Uint32(p[2*audioBytesPerSamp+4:])); v != -3 {
		t.Errorf("third right sample is %v, want -3", v)
	}
	if n, _ := a.Read(p); n != 0 {
		t.Errorf("empty queue while playing: read %d bytes, want 0", n)
	}

	// more than asked for stays queued, in order
	a.Write(make([][2]float32, 9))
	a.Write([][2]float32{{7, 8}})
	a.Read(p)
	if q := a.Queued(); q != 2 {
		t.Errorf("%d samples queued after reading 8 of 10, want 2", q)
	}
	if n, _ := a.Read(p); n != 2*audioBytesPerSamp || math.Float32frombits(binary.LittleEndian.Uint32(p[audioBytesPerSamp:])) != 7 {
		t.Errorf("read %d bytes, want 2 samples ending in 7", n)
	}

	// and once nothing has played for a while it is silence again
	a.played = time.Now().Add(-idleSilence)
	p[0] = 1
	if n, _ := a.Read(p); n != len(p) || p[0] != 0 {
		t.Errorf("idle again: read %d bytes starting with %d, want %d of silence", n, p[0], len(p))
	}
}
