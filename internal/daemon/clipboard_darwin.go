//go:build darwin

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// clipboardTimeout prevents clipboard operations from blocking the HTTP handler
// indefinitely (e.g. pbpaste on image clipboard can hang).
const clipboardTimeout = 5 * time.Second

// pasteboardSnapshotTimeout bounds the type query. It normally answers in
// about 0.1s; past this limit Type() falls back to reading the data.
const pasteboardSnapshotTimeout = 2 * time.Second

// pasteboardSnapshotJXA prints the pasteboard change count and its declared
// types. Listing types never asks the owning app for the data, so it stays
// fast when that app renders a large image lazily (seconds per request).
const pasteboardSnapshotJXA = `ObjC.import("AppKit");` +
	`var p=$.NSPasteboard.generalPasteboard;` +
	`var t=ObjC.deepUnwrap(p.types)||[];` +
	`String(p.changeCount)+"\n"+t.join("\n")`

// pngpasteFallbackPaths are checked when exec.LookPath fails, which happens
// in launchd environments where PATH doesn't include Homebrew directories.
var pngpasteFallbackPaths = []string{
	"/opt/homebrew/bin/pngpaste", // Apple Silicon Homebrew
	"/usr/local/bin/pngpaste",    // Intel Homebrew
}

type darwinClipboard struct {
	images *imageCache
}

func NewClipboardReader() ClipboardReader {
	return &darwinClipboard{images: newImageCache()}
}

// readPasteboardSnapshot is a variable so tests can count calls; the
// production path runs osascript from PATH (/usr/bin under launchd).
var readPasteboardSnapshot = func() (pasteboardSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pasteboardSnapshotTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", pasteboardSnapshotJXA).Output()
	if err != nil {
		return pasteboardSnapshot{}, fmt.Errorf("pasteboard type query: %w", err)
	}
	return parsePasteboardSnapshot(string(out))
}

// findPngpaste resolves the pngpaste binary path.
// First tries LookPath (works in interactive shells), then falls back to
// well-known Homebrew paths (needed for launchd background service).
func findPngpaste() string {
	if p, err := exec.LookPath("pngpaste"); err == nil {
		return p
	}
	for _, p := range pngpasteFallbackPaths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Type answers from the declared pasteboard types whenever they decide it.
//
// It must stay well under 3 seconds end to end: Claude Code kills its
// `xclip -o -t TARGETS` probe after 3s and reports "No image found", and the
// SSH round trips already spend part of that. Rendering the PNG here (the old
// pngpaste-based check) took 2.5-3.5s for lazily provided screenshots.
func (c *darwinClipboard) Type() (ClipboardInfo, error) {
	changeCount := int64(-1)
	if snap, err := readPasteboardSnapshot(); err == nil {
		changeCount = snap.ChangeCount
		switch classifyPasteboardTypes(snap.Types) {
		case verdictImage:
			// The image read follows within one round trip; start the
			// render now so it is ready, or in flight, when it arrives.
			go func() { _, _ = c.imageForChange(changeCount) }()
			return ClipboardInfo{Type: ClipboardImage, Format: "png"}, nil
		case verdictNotImage:
			return textClipboardInfo()
		}
	}

	// The types did not decide (a file reference, an unfamiliar type, or the
	// query failed): read the image itself, as before.
	if findPngpaste() != "" {
		_, err := c.imageForChange(changeCount)
		if err == nil || errors.Is(err, errClipboardOutputTooLarge) {
			// An oversized image is still an image; the image read
			// reports the limit to the client.
			return ClipboardInfo{Type: ClipboardImage, Format: "png"}, nil
		}
	}
	return textClipboardInfo()
}

func textClipboardInfo() (ClipboardInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "pbpaste")
	cmd.Env = utf8TextEnv(os.Environ())
	out, err := limitedCommandOutput(cmd, maxTextSize(), fmt.Sprintf("clipboard text exceeds %dMB limit", maxTextMB()))
	if errors.Is(err, errClipboardOutputTooLarge) {
		return ClipboardInfo{Type: ClipboardText}, nil
	}
	if err != nil {
		return ClipboardInfo{Type: ClipboardEmpty}, nil
	}
	if len(out) > 0 {
		return ClipboardInfo{Type: ClipboardText}, nil
	}
	return ClipboardInfo{Type: ClipboardEmpty}, nil
}

func (c *darwinClipboard) ImageBytes() ([]byte, error) {
	if findPngpaste() == "" {
		return nil, fmt.Errorf("pngpaste not found: install with 'brew install pngpaste'")
	}
	changeCount := int64(-1)
	if snap, err := readPasteboardSnapshot(); err == nil {
		changeCount = snap.ChangeCount
	}
	return c.imageForChange(changeCount)
}

// imageForChange renders the clipboard image at most once per pasteboard
// change count; concurrent callers share the in-flight render.
func (c *darwinClipboard) imageForChange(changeCount int64) ([]byte, error) {
	return c.images.get(changeCount, readPngpaste)
}

func readPngpaste() ([]byte, error) {
	pngpastePath := findPngpaste()
	if pngpastePath == "" {
		return nil, fmt.Errorf("pngpaste not found: install with 'brew install pngpaste'")
	}

	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, pngpastePath, "-")
	out, err := limitedCommandOutput(cmd, maxImageSize(), fmt.Sprintf("clipboard image exceeds %dMB limit", maxImageMB()))
	if err != nil {
		return nil, fmt.Errorf("no image in clipboard: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("clipboard image is empty")
	}
	return out, nil
}

func (c *darwinClipboard) Text() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "pbpaste")
	cmd.Env = utf8TextEnv(os.Environ())
	out, err := limitedCommandOutput(cmd, maxTextSize(), fmt.Sprintf("clipboard text exceeds %dMB limit", maxTextMB()))
	if err != nil {
		return "", fmt.Errorf("no text in clipboard: %w", err)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("clipboard text is empty")
	}
	return string(out), nil
}
