package daemon

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pasteboardSnapshot is what the macOS pasteboard can tell about its content
// without asking the owning application for the data itself: the declared
// types and the change counter that increments on every new copy.
type pasteboardSnapshot struct {
	ChangeCount int64
	Types       []string
}

// parsePasteboardSnapshot reads "<changeCount>\n<type>\n<type>..." as printed
// by the JXA snippet the darwin reader runs.
func parsePasteboardSnapshot(out string) (pasteboardSnapshot, error) {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	first := strings.TrimSpace(lines[0])
	count, err := strconv.ParseInt(first, 10, 64)
	if err != nil || count < 0 {
		return pasteboardSnapshot{}, fmt.Errorf("unexpected pasteboard change count %q", first)
	}
	snap := pasteboardSnapshot{ChangeCount: count}
	for _, line := range lines[1:] {
		if t := strings.TrimSpace(line); t != "" {
			snap.Types = append(snap.Types, t)
		}
	}
	return snap, nil
}

// Declared pasteboard types pngpaste turns into a PNG. Both the UTI and the
// legacy NSPasteboard names appear in practice, depending on the source app.
var pasteboardImageTypes = map[string]bool{
	"public.png":                     true,
	"public.tiff":                    true,
	"public.jpeg":                    true,
	"public.heic":                    true,
	"public.heif":                    true,
	"com.compuserve.gif":             true,
	"com.microsoft.bmp":              true,
	"org.webmproject.webp":           true,
	"com.adobe.pdf":                  true,
	"Apple PNG pasteboard type":      true,
	"NeXT TIFF v4.0 pasteboard type": true,
	"Apple PDF pasteboard type":      true,
}

// Types that carry text pbpaste can read. Their presence, with no image type
// and no file reference, means pngpaste has nothing to find.
var pasteboardTextTypes = map[string]bool{
	"public.utf8-plain-text":           true,
	"public.utf16-plain-text":          true,
	"public.utf16-external-plain-text": true,
	"public.plain-text":                true,
	"public.text":                      true,
	"public.rtf":                       true,
	"public.html":                      true,
	"NSStringPboardType":               true,
}

// pasteboardFileTypes reference files on disk. pngpaste reads an image file
// named by such a reference (a screenshot copied in Finder), so a file
// reference alone never decides the clipboard type.
var pasteboardFileTypes = map[string]bool{
	"public.file-url":       true,
	"NSFilenamesPboardType": true,
}

// pasteboardVerdict is the decision the declared types allow on their own.
type pasteboardVerdict int

const (
	// verdictUnknown: only reading the data (pngpaste) can tell.
	verdictUnknown pasteboardVerdict = iota
	// verdictImage: an image type is declared.
	verdictImage
	// verdictNotImage: text only; pngpaste would fail, skip it.
	verdictNotImage
)

func classifyPasteboardTypes(types []string) pasteboardVerdict {
	var hasText, hasFile bool
	for _, t := range types {
		switch {
		case pasteboardImageTypes[t]:
			return verdictImage
		case pasteboardFileTypes[t]:
			hasFile = true
		case pasteboardTextTypes[t]:
			hasText = true
		}
	}
	if hasText && !hasFile {
		return verdictNotImage
	}
	return verdictUnknown
}

// Cached image bytes are kept until the clipboard changes, but never longer
// than imageCacheDataTTL, so a large screenshot does not pin memory forever.
// A failed read is remembered only briefly: long enough that a burst of
// TARGETS probes does not start one pngpaste each, short enough that a
// transient failure clears by the next paste.
const (
	imageCacheDataTTL  = 2 * time.Minute
	imageCacheErrorTTL = 3 * time.Second
)

// imageCache holds the PNG for one pasteboard change count, and shares one
// in-flight read between concurrent callers. The macOS pasteboard owner may
// render a large image lazily, taking seconds per request, so the TARGETS
// check, the image read that follows it, the x11-bridge and doctor must not
// each pay for their own render.
type imageCache struct {
	mu       sync.Mutex
	now      func() time.Time
	entry    *imageCacheEntry
	inflight *imageFetch
}

type imageCacheEntry struct {
	changeCount int64
	data        []byte
	err         error
	at          time.Time
}

type imageFetch struct {
	changeCount int64
	done        chan struct{}
	data        []byte
	err         error
}

func newImageCache() *imageCache {
	return &imageCache{now: time.Now}
}

// get returns the image for changeCount, running fetch at most once per
// change count. A negative change count means the counter could not be read:
// nothing is cached and fetch always runs.
func (c *imageCache) get(changeCount int64, fetch func() ([]byte, error)) ([]byte, error) {
	if changeCount < 0 {
		return fetch()
	}

	c.mu.Lock()
	if e := c.entry; e != nil && e.changeCount == changeCount {
		ttl := imageCacheDataTTL
		if e.err != nil {
			ttl = imageCacheErrorTTL
		}
		if c.now().Sub(e.at) < ttl {
			c.mu.Unlock()
			return e.data, e.err
		}
	}
	if f := c.inflight; f != nil && f.changeCount == changeCount {
		c.mu.Unlock()
		<-f.done
		return f.data, f.err
	}
	f := &imageFetch{changeCount: changeCount, done: make(chan struct{})}
	c.inflight = f
	c.mu.Unlock()

	f.data, f.err = fetch()

	c.mu.Lock()
	// The change count only grows: a slow read for an older copy must not
	// replace what a newer copy already stored.
	if c.entry == nil || c.entry.changeCount <= changeCount {
		c.entry = &imageCacheEntry{changeCount: changeCount, data: f.data, err: f.err, at: c.now()}
	}
	if c.inflight == f {
		c.inflight = nil
	}
	c.mu.Unlock()
	close(f.done)
	return f.data, f.err
}
