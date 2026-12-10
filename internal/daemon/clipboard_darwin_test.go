//go:build darwin

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePasteboard puts fake osascript, pngpaste and pbpaste first on PATH.
// osascript prints dir/osascript.out (the snapshot), pngpaste appends one line
// to dir/pngpaste.calls, sleeps pngpasteDelay and prints dir/png, and pbpaste
// prints dir/text. Tests rewrite those files to change the "pasteboard".
func fakePasteboard(t *testing.T, pngpasteDelay string) string {
	t.Helper()
	dir := t.TempDir()
	scripts := map[string]string{
		"osascript": "d=$(dirname \"$0\")\ncat \"$d/osascript.out\"\n",
		"pngpaste": "d=$(dirname \"$0\")\necho call >> \"$d/pngpaste.calls\"\nsleep " + pngpasteDelay +
			"\n[ -s \"$d/png\" ] || exit 1\ncat \"$d/png\"\n",
		"pbpaste": "d=$(dirname \"$0\")\ncat \"$d/text\" 2>/dev/null\n",
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func writeFake(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func pngpasteCalls(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "pngpaste.calls"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "call")
}

// The regression: the TARGETS check rendered the whole PNG (pngpaste) just to
// learn the clipboard held an image. A lazily provided screenshot made that
// take 2.5-3.5s, Claude Code killed its 3s TARGETS probe, and the paste ended
// in "No image found". The type must come from the declared types alone, and
// the render it starts in the background must serve the image read.
func TestDarwinTypeDoesNotWaitForTheImageRender(t *testing.T) {
	dir := fakePasteboard(t, "2")
	writeFake(t, dir, "osascript.out", "42\npublic.png\nApple PNG pasteboard type\n")
	writeFake(t, dir, "png", "PNGDATA")
	c := NewClipboardReader()

	start := time.Now()
	info, err := c.Type()
	if err != nil {
		t.Fatalf("Type: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Type took %v; it must not wait for the 2s image render", elapsed)
	}
	if info.Type != ClipboardImage || info.Format != "png" {
		t.Fatalf("Type = %+v, want image/png", info)
	}

	data, err := c.ImageBytes()
	if err != nil {
		t.Fatalf("ImageBytes: %v", err)
	}
	if string(data) != "PNGDATA" {
		t.Fatalf("ImageBytes = %q", data)
	}
	if n := pngpasteCalls(t, dir); n != 1 {
		t.Fatalf("pngpaste ran %d times for one copy; the image read must reuse the render Type started", n)
	}

	// A new copy (higher change count) must be read again.
	writeFake(t, dir, "osascript.out", "43\npublic.png\n")
	writeFake(t, dir, "png", "NEWPNG")
	if data, err := c.ImageBytes(); err != nil || string(data) != "NEWPNG" {
		t.Fatalf("after a new copy ImageBytes = %q, %v", data, err)
	}
	if n := pngpasteCalls(t, dir); n != 2 {
		t.Fatalf("pngpaste calls = %d, want 2 after a new copy", n)
	}
}

func TestDarwinTypeTextOnlySkipsPngpaste(t *testing.T) {
	dir := fakePasteboard(t, "0")
	writeFake(t, dir, "osascript.out", "7\npublic.utf8-plain-text\nNSStringPboardType\n")
	writeFake(t, dir, "text", "hello")

	info, err := NewClipboardReader().Type()
	if err != nil {
		t.Fatalf("Type: %v", err)
	}
	if info.Type != ClipboardText {
		t.Fatalf("Type = %+v, want text", info)
	}
	if n := pngpasteCalls(t, dir); n != 0 {
		t.Fatalf("pngpaste ran %d times for a text-only clipboard", n)
	}
}

// A file copied in Finder declares a file URL, not an image; pngpaste reads
// the image file it points to, so that case keeps the data check.
func TestDarwinTypeFileReferenceStillReadsTheImage(t *testing.T) {
	dir := fakePasteboard(t, "0")
	writeFake(t, dir, "osascript.out", "9\npublic.file-url\npublic.utf8-plain-text\n")
	writeFake(t, dir, "png", "FILEPNG")
	writeFake(t, dir, "text", "Screenshot.png")
	c := NewClipboardReader()

	info, err := c.Type()
	if err != nil || info.Type != ClipboardImage {
		t.Fatalf("Type = %+v, %v; want image", info, err)
	}
	if data, err := c.ImageBytes(); err != nil || string(data) != "FILEPNG" {
		t.Fatalf("ImageBytes = %q, %v", data, err)
	}
	if n := pngpasteCalls(t, dir); n != 1 {
		t.Fatalf("pngpaste calls = %d, want 1 (Type's read is reused)", n)
	}
}

// When the type query fails, Type() keeps the old behavior.
func TestDarwinTypeFallsBackWhenTheTypeQueryFails(t *testing.T) {
	dir := fakePasteboard(t, "0")
	writeFake(t, dir, "osascript.out", "execution error: Not authorized (-1743)\n")
	writeFake(t, dir, "png", "PNG")
	c := NewClipboardReader()
	if info, err := c.Type(); err != nil || info.Type != ClipboardImage {
		t.Fatalf("Type = %+v, %v; want image from pngpaste", info, err)
	}

	writeFake(t, dir, "png", "")
	writeFake(t, dir, "text", "words")
	if info, err := c.Type(); err != nil || info.Type != ClipboardText {
		t.Fatalf("Type = %+v, %v; want text from pbpaste", info, err)
	}
}
