package ui

import (
	"encoding/binary"
	"math"
	"sync"
	"time"

	"github.com/ebitengine/oto/v3"
)

const (
	audioSampleRate   = 44100
	audioBytesPerSamp = 8 // float32 left and right
)

// idleSilence is how long the queue must have been empty before the
// player is fed silence: by then nothing is playing (a menu, a pause).
const idleSilence = 100 * time.Millisecond

type Audio struct {
	context    *oto.Context
	player     *oto.Player
	sampleRate float64

	// The samples waiting to be played, oldest first. The main loop adds
	// a frame's worth at a time and the player takes what it needs in one
	// go, so the lock is taken a few times per frame, not once per sample.
	mu     sync.Mutex
	queue  [][2]float32
	played time.Time // when the player last got samples
}

func NewAudio() *Audio {
	a := Audio{}
	a.queue = make([][2]float32, 0, audioSampleRate)
	return &a
}

// Write queues samples to be played. Those the queue has no room for,
// more than a second behind, are dropped.
func (a *Audio) Write(samples [][2]float32) {
	a.mu.Lock()
	n := min(len(samples), cap(a.queue)-len(a.queue))
	a.queue = append(a.queue, samples[:n]...)
	a.mu.Unlock()
}

// Queued returns how many samples are waiting to be played.
func (a *Audio) Queued() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.queue)
}

func (a *Audio) Start() error {
	context, ready, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:   audioSampleRate,
		ChannelCount: 2,
		Format:       oto.FormatFloat32LE,
		BufferSize:   50 * time.Millisecond,
	})
	if err != nil {
		return err
	}
	<-ready
	if err := context.Err(); err != nil {
		return err
	}
	a.context = context
	a.sampleRate = audioSampleRate

	a.player = context.NewPlayer(a)
	// keep the player's read-ahead small so emulated sound stays in sync
	a.player.SetBufferSize(audioSampleRate / 20 * audioBytesPerSamp)
	a.player.Play()
	return nil
}

// SetVolume sets the output volume, from 0 (silent) to 1 (full).
func (a *Audio) SetVolume(volume float64) {
	if a.player != nil {
		a.player.SetVolume(volume)
	}
}

func (a *Audio) Stop() error {
	if a.player == nil {
		return nil
	}
	a.player.Pause()
	return nil
}

// Read implements io.Reader for the oto player, which asks for 50 ms at
// a time. It hands over the samples queued so far and never waits for
// more, so playback does not block the emulator. Short of samples it
// returns fewer than asked for (the player then tries again a
// millisecond later, and has some 50 ms of its own to play meanwhile)
// rather than fill up with silence, which would be heard as a gap in the
// sound. Only when there has been nothing to play for a while does it
// return silence, so that the player does not keep asking.
func (a *Audio) Read(p []byte) (int, error) {
	a.mu.Lock()
	n := min(len(p)/audioBytesPerSamp, len(a.queue))
	for i, sample := range a.queue[:n] {
		binary.LittleEndian.PutUint32(p[i*audioBytesPerSamp:], math.Float32bits(sample[0]))
		binary.LittleEndian.PutUint32(p[i*audioBytesPerSamp+4:], math.Float32bits(sample[1]))
	}
	a.queue = a.queue[:copy(a.queue, a.queue[n:])]
	a.mu.Unlock()
	// played is only used here, on the player's goroutine
	if n > 0 {
		a.played = time.Now()
	} else if time.Since(a.played) >= idleSilence {
		n = len(p) / audioBytesPerSamp
		clear(p[:n*audioBytesPerSamp])
	}
	return n * audioBytesPerSamp, nil
}
