package daemon

import (
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParsePasteboardSnapshot(t *testing.T) {
	t.Parallel()
	got, err := parsePasteboardSnapshot("740\npublic.tiff\nNeXT TIFF v4.0 pasteboard type\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := pasteboardSnapshot{ChangeCount: 740, Types: []string{"public.tiff", "NeXT TIFF v4.0 pasteboard type"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	empty, err := parsePasteboardSnapshot("12\n")
	if err != nil || empty.ChangeCount != 12 || len(empty.Types) != 0 {
		t.Fatalf("empty pasteboard: got %+v, %v", empty, err)
	}

	for _, bad := range []string{"", "\n", "abc\npublic.png", "-1\npublic.png", "execution error: boom (-2700)"} {
		if _, err := parsePasteboardSnapshot(bad); err == nil {
			t.Errorf("parse(%q) must fail", bad)
		}
	}
}

func TestClassifyPasteboardTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		types []string
		want  pasteboardVerdict
	}{
		{"macOS screenshot", []string{"public.png", "Apple PNG pasteboard type"}, verdictImage},
		{"browser image with html", []string{"public.html", "public.tiff"}, verdictImage},
		{"legacy tiff name only", []string{"NeXT TIFF v4.0 pasteboard type"}, verdictImage},
		{"plain text", []string{"public.utf8-plain-text", "NSStringPboardType"}, verdictNotImage},
		{"rich text from a web page", []string{"public.html", "public.utf8-plain-text"}, verdictNotImage},
		// pngpaste reads the image file a Finder copy points to.
		{"file copied in Finder", []string{"public.file-url", "public.utf8-plain-text"}, verdictUnknown},
		{"unfamiliar types", []string{"com.example.private"}, verdictUnknown},
		{"empty pasteboard", nil, verdictUnknown},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := classifyPasteboardTypes(tt.types); got != tt.want {
				t.Fatalf("classify(%v) = %v, want %v", tt.types, got, tt.want)
			}
		})
	}
}

func TestImageCacheSharesOneReadPerChangeCount(t *testing.T) {
	t.Parallel()
	c := newImageCache()
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func() ([]byte, error) {
		calls.Add(1)
		<-release
		return []byte("png"), nil
	}

	var wg sync.WaitGroup
	results := make([][]byte, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = c.get(5, fetch)
		}(i)
	}
	// Let every caller reach the cache before the read finishes.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := calls.Load(); n != 1 {
		t.Fatalf("fetch ran %d times for one change count, want 1", n)
	}
	for i, r := range results {
		if string(r) != "png" {
			t.Fatalf("caller %d got %q", i, r)
		}
	}
	if data, _ := c.get(5, fetch); string(data) != "png" || calls.Load() != 1 {
		t.Fatalf("a later call for the same change count must be served from cache")
	}
	if _, _ = c.get(6, func() ([]byte, error) { calls.Add(1); return []byte("new"), nil }); calls.Load() != 2 {
		t.Fatalf("a new change count must read again")
	}
}

func TestImageCacheExpiry(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	c := newImageCache()
	c.now = func() time.Time { return now }
	var calls int
	failing := func() ([]byte, error) { calls++; return nil, errors.New("pngpaste failed") }

	if _, err := c.get(3, failing); err == nil {
		t.Fatal("want the read error")
	}
	if _, err := c.get(3, failing); err == nil || calls != 1 {
		t.Fatalf("a failure must be reused briefly (calls=%d)", calls)
	}
	now = now.Add(imageCacheErrorTTL)
	_, _ = c.get(3, failing)
	if calls != 2 {
		t.Fatalf("a failure must expire after %v (calls=%d)", imageCacheErrorTTL, calls)
	}

	ok := func() ([]byte, error) { calls++; return []byte("png"), nil }
	_, _ = c.get(4, ok)
	now = now.Add(imageCacheDataTTL - time.Second)
	_, _ = c.get(4, ok)
	if calls != 3 {
		t.Fatalf("image bytes must be reused within %v (calls=%d)", imageCacheDataTTL, calls)
	}
	now = now.Add(time.Second)
	_, _ = c.get(4, ok)
	if calls != 4 {
		t.Fatalf("image bytes must expire after %v (calls=%d)", imageCacheDataTTL, calls)
	}
}

func TestImageCacheUnknownChangeCountNeverCaches(t *testing.T) {
	t.Parallel()
	c := newImageCache()
	var calls int
	fetch := func() ([]byte, error) { calls++; return []byte("png"), nil }
	_, _ = c.get(-1, fetch)
	_, _ = c.get(-1, fetch)
	if calls != 2 {
		t.Fatalf("without a change count every call must read (calls=%d)", calls)
	}
}

func TestImageCacheSlowOlderReadDoesNotReplaceNewer(t *testing.T) {
	t.Parallel()
	c := newImageCache()
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_, _ = c.get(1, func() ([]byte, error) { <-release; return []byte("old"), nil })
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	if data, _ := c.get(2, func() ([]byte, error) { return []byte("new"), nil }); string(data) != "new" {
		t.Fatalf("got %q", data)
	}
	close(release)
	<-done
	var calls int
	data, _ := c.get(2, func() ([]byte, error) { calls++; return []byte("refetched"), nil })
	if string(data) != "new" || calls != 0 {
		t.Fatalf("the newer copy must stay cached, got %q (calls=%d)", data, calls)
	}
}
