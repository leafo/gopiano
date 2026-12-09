package engine

import (
	"math"
	"os"
	"testing"

	"github.com/leafo/gopiano/cache"
)

func loadBank(t *testing.T) *cache.Bank {
	bank, err := cache.Load(cache.DefaultPath())
	if os.IsNotExist(err) {
		t.Skip("no imported cache, run gopiano import first")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bank.Close() })
	return bank
}

// strongest frequency between lo and hi Hz, by brute force DFT
func peakFreq(x []float32, rate, lo, hi float64) float64 {
	best, bestMag := 0.0, 0.0
	for f := lo; f <= hi; f += 0.25 {
		var re, im float64
		w := 2 * math.Pi * f / rate
		for i, v := range x {
			re += float64(v) * math.Cos(w*float64(i))
			im += float64(v) * math.Sin(w*float64(i))
		}
		if m := re*re + im*im; m > bestMag {
			best, bestMag = f, m
		}
	}
	return best
}

func TestPitch(t *testing.T) {
	bank := loadBank(t)
	const rate = 48000

	// A4 is a sampled note, A#4 and G#4 are shifted from it
	for _, note := range []int{68, 69, 70} {
		e := New(bank, rate, Options{Gain: 1})
		e.NoteOn(note, 80)

		left := make([]float32, rate/2)
		right := make([]float32, rate/2)
		e.Render(left, right)

		want := 440 * math.Exp2(float64(note-69)/12)
		got := peakFreq(left[rate/10:], rate, want*0.95, want*1.05)
		if math.Abs(got-want) > 1.5 {
			t.Errorf("note %d: got %.2f Hz, want %.2f Hz", note, got, want)
		}
	}
}

func TestNoAllocs(t *testing.T) {
	bank := loadBank(t)
	e := New(bank, 48000, Options{Gain: 4})
	left := make([]float32, 64)
	right := make([]float32, 64)
	on := []byte{0x90, 60, 127}
	off := []byte{0x80, 60, 0}

	allocs := testing.AllocsPerRun(200, func() {
		e.HandleMIDI(on)
		e.Render(left, right)
		e.HandleMIDI(off)
		e.Render(left, right)
	})
	if allocs != 0 {
		t.Errorf("audio path allocated %v times per run", allocs)
	}
}

func TestPedalAndRelease(t *testing.T) {
	bank := loadBank(t)
	e := New(bank, 48000, Options{Gain: 0.5})
	buf := make([]float32, 48000)
	buf2 := make([]float32, 48000)

	e.SetPedal(true)
	e.NoteOn(60, 100)
	e.NoteOff(60)
	e.Render(buf, buf2)
	if e.ActiveVoices() != 1 {
		t.Fatalf("pedal should hold the note, %d voices", e.ActiveVoices())
	}

	e.SetPedal(false)
	e.Render(buf, buf2)
	if e.ActiveVoices() != 0 {
		t.Fatalf("note should end after pedal release, %d voices", e.ActiveVoices())
	}
}

func TestPolyphonyLimit(t *testing.T) {
	bank := loadBank(t)
	e := New(bank, 48000, Options{Polyphony: 8, Gain: 0.5})
	buf := make([]float32, 64)
	buf2 := make([]float32, 64)
	for n := 30; n < 90; n++ {
		e.NoteOn(n, 90)
		e.Render(buf, buf2)
	}
	// stolen voices fade out within 10ms
	for range 20 {
		e.Render(buf, buf2)
	}
	if v := e.ActiveVoices(); v > 8 {
		t.Errorf("%d voices active, limit is 8", v)
	}
}

func syntheticBank(rate int, amp float64) *cache.Bank {
	frames := rate // 1 second of 440 Hz stereo sine
	data := make([]int16, frames*2)
	for i := range frames {
		v := int16(math.Round(amp * 32767 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))))
		data[i*2] = v
		data[i*2+1] = v
	}
	return &cache.Bank{
		Header: cache.Header{
			Name:       "synthetic",
			SampleRate: rate,
			Zones: []cache.Zone{{
				Name:     "A4",
				BaseNote: 69,
				NoteLo:   0,
				NoteHi:   127,
				VelLo:    0,
				VelHi:    127,
				Volume:   1,
				Offset:   0,
				Frames:   int64(frames),
			}},
			DataFrames: int64(frames),
		},
		Data: data,
	}
}

func TestLimiterTransparentBelowThreshold(t *testing.T) {
	lim := newLimiter(48000)
	for i := range 2000 {
		x := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/48000))
		g := lim.gain(abs32(x))
		if g != 1 {
			t.Fatalf("frame %d: expected unity gain below threshold, got %v", i, g)
		}
		if y := softClip(x * g); y != x {
			t.Fatalf("frame %d: signal altered below threshold: %v != %v", i, y, x)
		}
	}
}

func TestLimiterPreventsClipping(t *testing.T) {
	const rate = 48000
	bank := syntheticBank(rate, 0.9)
	e := New(bank, rate, Options{Gain: 6})

	// stack a loud 5-note chord at +15.5 dB boost
	for _, n := range []int{60, 64, 67, 72, 76} {
		e.NoteOn(n, 127)
	}

	left := make([]float32, rate/2)
	right := make([]float32, rate/2)
	e.Render(left, right)

	var maxPeak float32
	for i := range left {
		p := max(abs32(left[i]), abs32(right[i]))
		if p > maxPeak {
			maxPeak = p
		}
		if p >= 1 {
			t.Fatalf("frame %d clipped: L=%v R=%v", i, left[i], right[i])
		}
	}
	if maxPeak < 0.85 {
		t.Fatalf("boosted chord unexpectedly quiet: peak=%v", maxPeak)
	}

	// a single loud sustained note should settle cleanly below limiterCeiling
	// (pure gain reduction, not riding the soft-clipper)
	e2 := New(bank, rate, Options{Gain: 4})
	e2.NoteOn(69, 127)
	l2, r2 := make([]float32, rate/2), make([]float32, rate/2)
	e2.Render(l2, r2)
	var steadyPeak float32
	for i := rate / 10; i < len(l2); i++ {
		if p := max(abs32(l2[i]), abs32(r2[i])); p > steadyPeak {
			steadyPeak = p
		}
	}
	if steadyPeak > limiterCeiling {
		t.Fatalf("steady-state peak %v exceeded limiter ceiling %v", steadyPeak, limiterCeiling)
	}

	// after silence, limiter should recover back to unity gain
	e.AllNotesOff()
	silence := make([]float32, rate)
	e.Render(silence, make([]float32, rate))
	if g := e.lim.gain(0); g != 1 {
		t.Fatalf("limiter did not recover to unity gain after silence: got %v", g)
	}
}

func TestLimiterStereoLink(t *testing.T) {
	lim := newLimiter(48000)
	// drive left loud, right quiet; both should be scaled by the same gain
	for range 200 {
		l, r := float32(2.0), float32(0.5)
		g := lim.gain(max(abs32(l), abs32(r)))
		outL, outR := softClip(l*g), softClip(r*g)
		if g < 1 && outL < softClipKnee {
			ratio := outL / outR
			if math.Abs(float64(ratio-4.0)) > 1e-4 {
				t.Fatalf("stereo balance shifted: L/R ratio = %v, want 4.0", ratio)
			}
		}
	}
}
