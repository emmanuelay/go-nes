package nes

import "testing"

// TestAudioSinks checks that the samples go where the last call of
// SetAudioBuffer and SetAudioChannel said, and nowhere else.
func TestAudioSinks(t *testing.T) {
	console := newAnimatedConsole(t, 0)
	console.SetAudioSampleRate(44100)
	channel := make(chan [2]float32, 4096)
	buffer := make([][2]float32, 4096)
	const frame = 44100 / 61 // a frame has more samples than this
	console.StepFrame()      // the first one is short

	console.SetAudioChannel(channel)
	console.StepFrame()
	if len(channel) < frame || console.ReadAudio(buffer) != 0 {
		t.Fatal("the channel did not get the samples")
	}

	console.SetAudioBuffer(len(buffer))
	sent := len(channel)
	console.StepFrame()
	if n := console.ReadAudio(buffer); n < frame || len(channel) != sent {
		t.Fatalf("the buffer got %d samples and the channel %d", n, len(channel)-sent)
	}

	console.SetAudioChannel(channel)
	console.StepFrame()
	if len(channel) < sent+frame || console.ReadAudio(buffer) != 0 {
		t.Fatal("the channel did not get the samples back")
	}

	console.SetAudioChannel(nil)
	sent = len(channel)
	console.StepFrame()
	if len(channel) != sent || console.ReadAudio(buffer) != 0 {
		t.Fatal("samples were delivered with no channel and no buffer")
	}
}
