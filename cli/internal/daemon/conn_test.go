package daemon

import (
	"context"
	"errors"
	"image"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onehumanbeing/esp32-iphone-agent/cli/internal/pointer"
	"github.com/onehumanbeing/esp32-iphone-agent/cli/internal/proto"
	"github.com/onehumanbeing/esp32-iphone-agent/cli/internal/video"
)

// Synthetic mirrors used by the daemon tests bypass FFmpeg.
func (c *Conn) testFrame(f video.Frame) {
	c.mu.Lock()
	gen := c.epoch
	c.mu.Unlock()
	c.onFrame(gen, f)
}

func TestOldDecoderCannotReplaceNewSessionFrame(t *testing.T) {
	c := newConn("0123456789ab", "board", "")
	c.epoch = 2
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	c.onFrame(1, video.Frame{Img: img, TS: 31000})
	if c.Frame() != nil {
		t.Fatal("old decoder repopulated a new session's empty frame")
	}
	c.onFrame(2, video.Frame{Img: img, TS: 900})
	c.onFrame(1, video.Frame{Img: img, TS: 32000})
	if c.captureTS != 900 {
		t.Fatalf("new session's frame was replaced with an old timestamp: %d", c.captureTS)
	}
}

func TestWaitForMirrorKeyframe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newConn("0123456789ab", "board", "")
		c.onStatus([]byte(`{"ap":"streaming","fz":1}`))
		if err := c.waitForMirror(t.Context(), time.Hour); !errors.Is(err, errFrozen) {
			t.Fatalf("legacy firmware: %v", err)
		}
		c.onStatus([]byte(`{"ap":"streaming","fz":1,"kfr":1}`))
		done := make(chan error, 1)
		go func() { done <- c.waitForMirror(t.Context(), time.Minute) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("returned before the new keyframe: %v", err)
		default:
		}
		c.onStatus([]byte(`{"fz":0}`))
		if err := <-done; err != nil {
			t.Fatalf("keyframe restored: %v", err)
		}
		c.onStatus([]byte(`{"fz":1}`))
		if err := c.waitForMirror(t.Context(), time.Second); err == nil || !strings.Contains(err.Error(), "waiting for a new mirroring keyframe") {
			t.Fatalf("timeout awaiting recovery: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.waitForMirror(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled recovery: %v", err)
		}
		c.links, c.sess = 1, &proto.Session{}
		go func() { done <- c.waitForMirror(t.Context(), time.Hour) }()
		synctest.Wait()
		c.mu.Lock()
		c.sess = nil
		c.signalFrameWaiters()
		c.mu.Unlock()
		if err := <-done; !errors.Is(err, proto.ErrSession) {
			t.Fatalf("disconnect while waiting: %v", err)
		}
	})
}

// Status-only tests have no transport attached.
func (c *Conn) onStatus(b []byte) { c.mu.Lock(); s := c.sess; c.mu.Unlock(); c.onSessionStatus(s, b) }

// noteApp takes s.mu while Server.conn / devices / closeAll hold s.mu and then
// take c.mu, so onStatus must release c.mu before invoking the app callback.
func TestOnStatusNotifiesAfterReleasingConnMu(t *testing.T) {
	c := newConn("0123456789ab", "test", "")

	called := false
	c.onApp = func() {
		called = true
		acquired := make(chan struct{})
		go func() {
			c.mu.Lock()
			c.mu.Unlock()
			close(acquired)
		}()
		select {
		case <-acquired:
		case <-time.After(3 * time.Second):
			// Return so onStatus can release c.mu; blocking here would hang the test.
			t.Error("app callback ran while c.mu was still held")
		}
	}

	c.onStatus([]byte(`{"owner":"app","busy":1}`))
	if !called {
		t.Fatal("app callback was not invoked for owner: app")
	}
}

// #192: a pointer move StallAfter ago with no frame from AirPlay since is a stall; a missing vage is unknown.
func TestStalledVideo(t *testing.T) {
	c := newConn("0123456789ab", "test", "")
	moved := time.Now().Add(-5 * time.Second)
	c.lastMove = moved
	if _, ok := c.stalledNow(); ok {
		t.Fatal("no status yet: unknown, not stalled")
	}
	c.onStatus([]byte(`{"ap":"streaming","fz":0}`)) // firmware before vage in the compact status
	if _, ok := c.stalledNow(); ok {
		t.Fatal("no vage: unknown, not stalled")
	}
	c.onStatus([]byte(`{"ap":"streaming","fz":0,"vage":12000}`))
	if age, ok := c.stalledNow(); !ok || age < 11*time.Second {
		t.Fatalf("stalled = %v %v", age, ok)
	}
	if !strings.Contains(whyNotFound(c, moved, pointer.ErrNotFound).Error(), "video stale") {
		t.Fatal("pointer not found on a stalled stream must say the video is stale")
	}
	c.onStatus([]byte(`{"ap":"streaming","up":1}`)) // a later status without vage forgets the old one
	if _, ok := c.stalledNow(); ok {
		t.Fatal("vage from an older status was kept")
	}
	c.onStatus([]byte(`{"ap":"streaming","vage":3000}`)) // a frame came after the move
	if _, ok := c.stalledNow(); ok {
		t.Fatal("a frame after the move is not a stall")
	}
	c.onStatus([]byte(`{"ap":"streaming","vage":12000}`))
	c.lastMove = time.Now().Add(-2 * time.Second) // too recent to tell
	if _, ok := c.stalledNow(); ok {
		t.Fatal("a move 2 s ago is too recent to call a stall")
	}
	c.lastMove = moved
	c.captured = time.Now() // our own stream decoded a frame since
	if _, ok := c.stalledNow(); ok {
		t.Fatal("a decoded frame after the move is not a stall")
	}
	if err := whyNotFound(c, moved, pointer.ErrNotFound); err != pointer.ErrNotFound {
		t.Fatalf("not stalled: keep the pointer message, got %v", err)
	}
}

func TestSwitchingSourceInvalidatesPointerVerification(t *testing.T) {
	c := newConn("0123456789ab", "board", "")
	c.onStatus([]byte(`{"ap":"streaming","src":"iPhone13,2"}`))
	size := image.Pt(480, 1040)
	c.checkedSize = size
	c.onStatus([]byte(`{"up":200}`))
	if c.checkedSize != size {
		t.Fatal("compact status cleared the verified display")
	}
	c.onStatus([]byte(`{"ap":"streaming","src":"iPhone18,1"}`))
	if c.checkedSize != (image.Point{}) {
		t.Fatal("another phone retained the previous pointer check")
	}
}
