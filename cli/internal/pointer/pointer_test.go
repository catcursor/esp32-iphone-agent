package pointer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDevice records commands and, as a phone would, tracks where the pointer is in mouse units.
type fakeDevice struct {
	mu    sync.Mutex
	sent  []string
	x, y  int
	fail  map[string]bool
	why   string // the error a failing command returns (default: unknown command)
	moved time.Time
}

func (d *fakeDevice) Links() int { return 1 }

func (d *fakeDevice) Send(_ context.Context, line string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent = append(d.sent, line)
	cmd, arg, _ := strings.Cut(line, " ")
	if d.fail[cmd] {
		if d.why != "" {
			return errors.New(d.why)
		}
		return fmt.Errorf("err unknown command")
	}
	switch cmd {
	case "home":
		d.x, d.y = 0, 0
	case "move":
		var dx, dy int
		fmt.Sscanf(arg, "%d %d", &dx, &dy)
		d.x, d.y = max(0, d.x+dx), max(0, d.y+dy)
	}
	d.moved = time.Now()
	return nil
}

func nosleep(context.Context, time.Duration) error { return nil }

func newPointer(t *testing.T, d Device, s Screen) *Pointer {
	p := New(d, s, filepath.Join(t.TempDir(), "cal.json"))
	p.Sleep = nosleep
	return p
}

func TestPointerReferencesEdgesEveryTenGestures(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25) // span 400 x 800
	for i := 0; i < 11; i++ {
		if err := p.Point(context.Background(), 0.5, 0.5, false); err != nil {
			t.Fatal(err)
		}
	}
	refs := 0
	for _, cmd := range d.sent {
		if cmd == "move 0 -5000 40" {
			refs++
		}
	}
	if refs != 2 || slices.Contains(d.sent, "home") || d.x != 200 || d.y != 400 {
		t.Fatalf("sent %v, ended at %d,%d", d.sent, d.x, d.y)
	}
}

func TestDoubleTapClicksTwiceInPlace(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25)
	if err := p.Tap(context.Background(), 0.5, 0.5, false, false, 2); err != nil {
		t.Fatal(err)
	}
	if n := len(d.sent); n < 2 || d.sent[n-1] != "click" || d.sent[n-2] != "click" {
		t.Fatalf("sent %v", d.sent)
	}
}

func TestChineseIsTypedAsPinyin(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	for _, s := range []string{"hello world", "拿铁 3杯", "café 👋"} {
		p.Type(context.Background(), s)
	}
	if _, err := p.Type(context.Background(), "👋"); err == nil {
		t.Fatal("emoji-only text was typed")
	}
	want := []string{"type hello", "key space", "type world", "type natie", "key space", "type 3bei", "type cafe"}
	if fmt.Sprint(d.sent) != fmt.Sprint(want) {
		t.Fatalf("sent %q", d.sent)
	}
}

func TestFreshCalibrationHasNoDriftAndSurvivesARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cal.json")
	p := New(&fakeDevice{}, nil, file)
	if p.Calibrated() {
		t.Fatal("calibrated without a file")
	}
	p.FinishCalibration(0.5, 0.25)
	if p.Drift() != 0 {
		t.Fatal("drift")
	}
	again := New(&fakeDevice{}, nil, file)
	if *again.Span != (Span{400, 800}) {
		t.Fatalf("span %+v", again.Span)
	}
}

func TestHomeSwipeIsAFlickFromTheHomeBar(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25)
	if err := p.HomeSwipe(context.Background()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.sent, ",")
	if !strings.Contains(joined, "press") || d.sent[len(d.sent)-1] != "release" || !strings.Contains(joined, "move 0 -676") {
		t.Fatalf("sent %v", d.sent)
	}
}

func TestGoHomeFallsBackWithoutTheHomeKey(t *testing.T) {
	d := &fakeDevice{fail: map[string]bool{"homescreen": true}}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25)
	if err := p.GoHome(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if d.sent[0] != "homescreen" || d.sent[1] != "key cmd+h" || d.sent[len(d.sent)-1] != "release" {
		t.Fatalf("sent %v", d.sent)
	}
}

func TestGoHomeOverBluetoothFlicksWithoutCmdH(t *testing.T) {
	d := &fakeDevice{fail: map[string]bool{"homescreen": true}, why: "err no Home key over Bluetooth HID: swipe up from the home bar"}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25)
	if err := p.GoHome(context.Background()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.sent, ",")
	if d.sent[0] != "homescreen" || strings.Contains(joined, "cmd+h") || !strings.Contains(joined, "press") {
		t.Fatalf("sent %v", d.sent)
	}
}

func TestLongPressHoldsThenReleases(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	p.FinishCalibration(0.5, 0.25)
	var held time.Duration
	p.Sleep = func(_ context.Context, dd time.Duration) error { held = dd; return nil }
	p.LongPress(context.Background(), 0.25, 0.5, 2*time.Second)
	if held != 2*time.Second || fmt.Sprint(d.sent[len(d.sent)-4:]) != "[move 100 0 move 0 200 press release]" {
		t.Fatalf("sent %v held %v", d.sent, held)
	}
}

func TestSavedCalibrationAppliesOffsetLargerThanTenPercent(t *testing.T) {
	p := newPointer(t, &fakeDevice{}, nil)
	p.Span = &Span{548, 1186}
	p.remember("x", [2]float64{150.0 / 548, 272.0 / 720})
	p.remember("x", [2]float64{350.0 / 548, 535.0 / 720})
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	reloaded := New(&fakeDevice{}, nil, p.file)
	for _, target := range []struct{ pixel, units int }{{276, 153}, {650, 437}} {
		if got := reloaded.dx(float64(target.pixel) / 720); got != target.units {
			t.Errorf("pixel %d: got %d mouse units, want %d", target.pixel, got, target.units)
		}
	}
}

func TestFixLearnsAnOffset(t *testing.T) {
	p := newPointer(t, &fakeDevice{}, nil)
	p.FinishCalibration(0.5, 0.25)
	for _, aimed := range []float64{0.2, 0.5, 0.8} {
		p.remember("x", [2]float64{aimed, aimed + 0.02}) // always lands 2% right
	}
	if got := p.Fix(0.5, "x"); math.Abs(got-0.48) > 1e-9 {
		t.Fatalf("fix %v", got)
	}
	if math.Abs(p.Drift()-0.02) > 1e-9 {
		t.Fatalf("drift %v", p.Drift())
	}
}

func TestFourPointFitCompensatesEveryRelativeMovementAfterReload(t *testing.T) {
	// Pixel gain 1.25 per raw unit, plus 5 pixels for each nonzero stroke.
	span, offset, err := fitStrokes(400, 505.0/1000, 525.0/1000)
	if err != nil || span != 800 || math.Abs(offset-4) > 1e-9 {
		t.Fatalf("span %d offset %f err %v", span, offset, err)
	}
	d := &fakeDevice{}
	p := newPointer(t, d, nil)
	p.Span, p.strokeOffset = &Span{span, span}, [2]float64{offset, offset}
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	p = New(d, nil, p.file)
	p.pos, p.link = &[2]float64{100, 100}, d.Links()
	for _, target := range [][2]int{{150, 50}, {151, 50}, {100, 100}} {
		if err := p.moveTo(t.Context(), target[0], target[1], false); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(d.sent, ","); got != "move 46 0,move 0 -46,move -46 0,move 0 46" {
		t.Fatal(got)
	}
}

// fakeScreen draws the fake device's pointer, with true span 410 x 870 and an offset.
type fakeScreen struct{ d *fakeDevice }

func (s *fakeScreen) Live() bool { return true }

func (s *fakeScreen) Frame() image.Image {
	s.d.mu.Lock()
	x, y := s.d.x, s.d.y
	s.d.mu.Unlock()
	fx, fy := 0.01+float64(x)/410, 0.005+float64(y)/870
	return frame(fx*W, fy*H)
}

func (s *fakeScreen) Settled(context.Context, time.Duration, time.Duration, time.Duration) {}

func (s *fakeScreen) Fresh(_ context.Context, since time.Time, _ time.Duration) image.Image {
	return s.Frame()
}

func TestCalibrationFindsTheSpanFromTheScreen(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, &fakeScreen{d})
	if err := p.Calibrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if math.Abs(float64(p.Span.W-410)) > 12 || math.Abs(float64(p.Span.H-870)) > 25 {
		t.Fatalf("span %+v", p.Span)
	}
	// the stops' offset is learned too: a tap at the middle lands there
	p.Point(context.Background(), 0.5, 0.5, false)
	fx, fy := 0.01+float64(d.x)/410, 0.005+float64(d.y)/870
	if math.Abs(fx-0.5) > 0.01 || math.Abs(fy-0.5) > 0.01 {
		t.Fatalf("landed at %.3f, %.3f", fx, fy)
	}
}

func TestCalibrationFailsWhenThePointerIsInvisible(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, &blankScreen{})
	if err := p.Calibrate(context.Background()); err != ErrNotFound {
		t.Fatalf("err %v", err)
	}
}

func TestVerificationUsesHeldOutPointsWithoutChangingCalibration(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, &fakeScreen{d})
	r, err := p.Recalibrate(t.Context())
	if err != nil || !r.Verified || len(r.Samples) != 2 {
		t.Fatalf("calibration %+v: %v", r, err)
	}
	original, err := os.ReadFile(p.file)
	if err != nil {
		t.Fatal(err)
	}
	p.Span.W = 510 // a changed mouse sensitivity or stale mapping
	r, err = p.CheckAccuracy(t.Context())
	if !errors.Is(err, ErrVerification) || r.Verified || len(r.Samples) == 0 || r.Samples[0].ErrorPx <= r.ToleranceX {
		t.Fatalf("inaccurate mapping %+v: %v", r, err)
	}
	p.screen = blankScreen{}
	if _, err := p.Recalibrate(t.Context()); err == nil {
		t.Fatal("calibrated against an invisible pointer")
	}
	after, err := os.ReadFile(p.file)
	if err != nil || string(original) != string(after) {
		t.Fatal("unsuccessful verification or recalibration overwrote the saved mapping", err)
	}
	if slices.Contains(d.sent, "click") || slices.Contains(d.sent, "press") {
		t.Fatal("verification pressed on the screen", d.sent)
	}
}

func TestExplicitAimRequiresVisiblePointer(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, blankScreen{})
	p.Span = &Span{410, 870}
	if err := p.Tap(t.Context(), .45, .33, true, true, 1); err == nil || slices.Contains(d.sent, "click") {
		t.Fatal("clicked despite missing target-level verification", err, d.sent)
	}
}

type blankScreen struct{}

type missingProbeFrame struct {
	fakeScreen
	missing, calls int
}

func (s *missingProbeFrame) Fresh(ctx context.Context, since time.Time, wait time.Duration) image.Image {
	s.calls++
	if s.calls == s.missing {
		return nil
	}
	return s.fakeScreen.Fresh(ctx, since, wait)
}

func TestMissingProbeFrameDoesNotRetryAsAnOpticalMiss(t *testing.T) {
	for _, missing := range []int{1, 2} {
		d := &fakeDevice{}
		screen := &missingProbeFrame{fakeScreen: fakeScreen{d}, missing: missing}
		p := newPointer(t, d, screen)
		p.Span = &Span{410, 870}
		report, err := p.CheckAccuracy(t.Context())
		if !errors.Is(err, ErrProbeFrame) || errors.Is(err, ErrVerification) || report.Verified {
			t.Fatal(missing, report, err)
		}
		if screen.calls != missing || slices.Contains(d.sent, "click") || slices.Contains(d.sent, "press") || d.sent[len(d.sent)-1] != "move -12 0" {
			t.Fatalf("missing frame %d: expected one probe with the pointer returned, got %v (%d fresh calls)", missing, d.sent, screen.calls)
		}
	}
}

func (blankScreen) Live() bool                                                           { return true }
func (blankScreen) Frame() image.Image                                                   { return frame(-100, -100) }
func (blankScreen) Settled(context.Context, time.Duration, time.Duration, time.Duration) {}
func (blankScreen) Fresh(context.Context, time.Time, time.Duration) image.Image {
	return frame(-100, -100)
}

// Vision, ported from VisionTests.swift.

const W, H = 498.0, 1080.0

// frame is a synthetic home screen: gradient background and a pointer dot at px, py.
func frame(px, py float64) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, int(W), int(H)))
	for y := 0; y < int(H); y++ {
		for x := 0; x < int(W); x++ {
			c := color.RGBA{40, uint8(60 + y/10), 120, 255}
			if (float64(x)-px)*(float64(x)-px)+(float64(y)-py)*(float64(y)-py) <= 12.5*12.5 {
				c = color.RGBA{200, 200, 200, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestPointerIsFoundFromANudge(t *testing.T) {
	pt, ok := Locate(frame(262, 856), frame(274, 856), Point{0.5, 0.8}, 12/W, Point{0.12, 0.08})
	if !ok || math.Abs(pt.X*W-262) > 3 || math.Abs(pt.Y*H-856) > 3 {
		t.Fatalf("found %v %+v", ok, pt)
	}
}

func TestPointerNotFoundWhenNothingMoved(t *testing.T) {
	f := frame(262, 856)
	if _, ok := Locate(f, f, Point{0.5, 0.8}, 12/W, Point{0.12, 0.08}); ok {
		t.Fatal("found a pointer in two equal frames")
	}
}

func TestLowContrastPointerRequiresAReversibleHorizontalMovement(t *testing.T) {
	const w, h = 360, 640
	drawCursor := func(cx int, show bool, noise int) image.Image {
		f := image.NewGray(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				v := 95
				if show && (x-cx)*(x-cx)+(y-320)*(y-320) <= 12*12 {
					v -= 21
				}
				f.SetGray(x, y, color.Gray{Y: uint8(v + (x+y+noise)%3)})
			}
		}
		return f
	}
	before, after, back := drawCursor(160, true, 0), drawCursor(171, true, 1), drawCursor(160, true, 2)
	center, reach := Point{.5, .5}, Point{.5, .5}
	p, ok := LocateBack(before, after, back, center, 11./w, reach)
	if !ok || math.Abs(p.X*w-160) > 2 || math.Abs(p.Y*h-320) > 2 {
		t.Fatal("missed a translucent cursor", p, ok)
	}
	if _, ok := LocateBack(before, drawCursor(160, false, 1), back, center, 11./w, reach); ok {
		t.Fatal("a blinking stationary disc was mistaken for pointer motion")
	}
}

func TestCircleCenterOnBrightLineWithShorterThanCommandedNudge(t *testing.T) {
	const w, h = 360, 640
	frameAt := func(cx int) image.Image {
		f := image.NewGray(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				value := 28
				if x+y/2 >= 316 && x+y/2 <= 319 {
					value = 236
				}
				if (x-cx)*(x-cx)+(y-320)*(y-320) <= 18*18 {
					value = (value*3 + 68) / 4
				}
				f.SetGray(x, y, color.Gray{Y: uint8(value)})
			}
		}
		return f
	}
	for _, dx := range []int{11, -11} {
		before := frameAt(162)
		pt, ok := LocateBack(before, frameAt(162+dx), before, Point{.5, .5}, float64(2*dx)/w, Point{.5, .5})
		if !ok || math.Abs(pt.X*w-162) > 1 || math.Abs(pt.Y*h-320) > 1 {
			t.Fatalf("nudge %d: got %+v, found=%v", dx, pt, ok)
		}
	}
}

func TestPointerFarFromTheTargetIsFoundWithAFullScreenSearch(t *testing.T) {
	before, after := frame(354, 136), frame(366, 136)
	if _, ok := Locate(before, after, Point{0.9, 0.1}, 12/W, Point{0.12, 0.08}); ok {
		t.Fatal("found outside the window")
	}
	pt, ok := Locate(before, after, Point{0.5, 0.5}, 12/W, Point{0.5, 0.5})
	if !ok || math.Abs(pt.X*W-354) > 3 || math.Abs(pt.Y*H-136) > 3 {
		t.Fatalf("found %v %+v", ok, pt)
	}
}

// fastScreen: a high Tracking Speed on a narrow phone (#200): 300 units cross the screen and home leaves the pointer
// 13% in, so 350 units run into the right edge, where it stays stuck and a wiggle moves nothing.
type fastScreen struct{ d *fakeDevice }

func (s *fastScreen) at() (float64, float64) {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	return math.Min(0.13+float64(s.d.x)/300, 1), math.Min(0.005+float64(s.d.y)/650, 1)
}
func (s *fastScreen) Live() bool { return true }
func (s *fastScreen) Frame() image.Image {
	x, y := s.at()
	return frame(x*W, y*H)
}
func (s *fastScreen) Settled(context.Context, time.Duration, time.Duration, time.Duration) {}
func (s *fastScreen) Fresh(context.Context, time.Time, time.Duration) image.Image          { return s.Frame() }

func TestCalibrationHalvesTheStopsWhenThePointerRunsIntoTheEdge(t *testing.T) {
	d := &fakeDevice{}
	p := newPointer(t, d, &fastScreen{d})
	p.CornerCalibration = true
	if err := p.Calibrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if math.Abs(float64(p.Span.W-300)) > 15 || math.Abs(float64(p.Span.H-650)) > 30 {
		t.Fatalf("span %+v", p.Span)
	}
	if math.Abs(p.Origin[0]-0.13) > 0.02 {
		t.Fatalf("origin %v", p.Origin)
	}
}
