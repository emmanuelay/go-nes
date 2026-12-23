package nes

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkFrame emulates frames the way a front end does, collecting
// the sound of each. It runs the ROMs listed in NES_BENCH_ROMS (separated
// like PATH), or else the animated program on mappers 0 and 4. The CPU
// profile the builds are optimized with is taken from these benchmarks:
// see "Profile-guided optimization" in README.md.
func BenchmarkFrame(b *testing.B) {
	benchmarkFrames(b, 0)
}

// BenchmarkRunAhead is BenchmarkFrame with a frame of run-ahead.
func BenchmarkRunAhead(b *testing.B) {
	benchmarkFrames(b, 1)
}

func benchmarkFrames(b *testing.B, ahead int) {
	type game struct {
		name       string
		newConsole func(b *testing.B) *Console
	}
	var games []game
	for _, rom := range filepath.SplitList(os.Getenv("NES_BENCH_ROMS")) {
		games = append(games, game{filepath.Base(rom), func(b *testing.B) *Console {
			console, err := NewConsole(rom)
			if err != nil {
				b.Fatal(err)
			}
			return console
		}})
	}
	if len(games) == 0 {
		for _, mapper := range []byte{0, 4} {
			games = append(games, game{fmt.Sprintf("animated/mapper%d", mapper), func(b *testing.B) *Console {
				return newAnimatedConsole(b, mapper)
			}})
		}
	}
	for _, game := range games {
		b.Run(game.name, func(b *testing.B) {
			console := game.newConsole(b)
			samples := make([][2]float32, 4096)
			console.SetAudioBuffer(len(samples))
			console.SetAudioSampleRate(44100)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				console.StepFrame()
				if ahead > 0 {
					console.RunAhead(ahead)
				}
				console.ReadAudio(samples)
			}
		})
	}
}
