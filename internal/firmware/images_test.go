package firmware

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPrintersShareDownloadButOwnTheirTransfers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p, u := fixture(t)
		var requests atomic.Int32
		reader, writer := io.Pipe()
		s.cache.client.Transport = transport(func(*http.Request) *http.Response {
			if requests.Add(1) != 1 {
				return reply(500, "")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: reader, ContentLength: int64(len(sample))}
		})
		s.jobs = make(map[string]*attempt)
		for _, id := range []string{"first", "second"} {
			s.jobs[id] = &attempt{id: id, selection: u, size: int64(len(sample)), state: progress{Phase: "downloading"}}
			s.limitLocked(s.jobs[id], copyLimit)
		}
		for _, j := range s.jobs {
			s.workers.Go(func() { s.prepare(j) })
		}
		synctest.Wait()
		if _, err := io.WriteString(writer, sample[:5]); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		first, second := s.jobs["first"], s.jobs["second"]
		if first.state.Percent == 0 || second.state.Percent != first.state.Percent {
			t.Errorf("progress not shared: %+v %+v", first.state, second.state)
		}
		if _, err := io.WriteString(writer, sample[5:]); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		s.workers.Wait()
		if first.state.Phase != "ready" || second.state.Phase != "ready" || first.file == second.file {
			t.Fatalf("expected two independent transfers: %+v %+v", first, second)
		}
		// PCL deletes the first source when it lands on the printer.
		if err := os.Remove(first.file); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(second.file); err != nil || string(data) != sample {
			t.Fatal("second printer lost its source", err)
		}
		s.close()
		restarted := newCache(p.dir, s.cache.client)
		path, err := restarted.stage(t.Context(), s.cache.data.Body[0].Assets[0], func(int) {})
		if err != nil || requests.Load() != 1 {
			t.Fatalf("expected one download across printers and restarts, got %d: %v", requests.Load(), err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != sample {
			t.Fatal("lost cached firmware", err)
		}
	})
}

func TestCachedImageRequiresMatchingAsset(t *testing.T) {
	s, _, _ := fixture(t)
	c := s.cache
	original := c.data.Body[0].Assets[0]
	otherID, otherDigest := original, original
	otherID.ID++
	otherDigest.Digest = "sha256:" + strings.Repeat("0", 64)
	var requests int
	c.client.Transport = transport(func(*http.Request) *http.Response {
		requests++
		if requests == 1 {
			return reply(200, sample)
		}
		return reply(404, "")
	})
	for _, image := range []asset{original, otherID, otherDigest, original} {
		_, err := c.stage(t.Context(), image, func(int) {})
		if (err == nil) != (image == original) {
			t.Fatalf("wrong image for asset %d %s: %v", image.ID, image.Digest, err)
		}
	}
	if requests != 3 {
		t.Fatalf("got %d requests, want 3", requests)
	}
}

func TestCachedImageLifetimeAndIntegrity(t *testing.T) {
	s, p, _ := fixture(t)
	c := s.cache
	image := c.data.Body[0].Assets[0]
	stage := func(want int) {
		t.Helper()
		path, err := c.stage(t.Context(), image, func(int) {})
		if err != nil || p.images != want {
			t.Fatalf("got %d downloads, want %d: %v", p.images, want, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != sample {
			t.Fatal("staged bad firmware", err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	stage(1)
	files, err := os.ReadDir(c.imageDir)
	if err != nil || len(files) != 1 {
		t.Fatal("expected a single verified image", files, err)
	}
	path := filepath.Join(c.imageDir, files[0].Name())
	downloaded := time.Now().Add(-imageLifetime)
	if err := os.Chtimes(path, downloaded, downloaded); err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return downloaded.Add(imageLifetime - time.Minute) }
	stage(1)
	// Reuse must not extend the window, even before the next sweep.
	c.now = time.Now
	stage(2)
	for i, bad := range []string{"short", strings.Repeat("x", len(sample))} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		stage(3 + i)
	}
	if files, err := os.ReadDir(c.printDir); err != nil || len(files) != 0 {
		t.Fatal("invalid staging files left behind", files, err)
	}
}

func TestSharedDownloadFailureAllowsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := fixture(t)
		c := s.cache
		image := c.data.Body[0].Assets[0]
		var requests atomic.Int32
		release := make(chan struct{})
		c.client.Transport = transport(func(*http.Request) *http.Response {
			if requests.Add(1) == 1 {
				<-release
				return reply(200, strings.Repeat("x", len(sample)))
			}
			return reply(200, sample)
		})
		for range 2 {
			s.workers.Go(func() {
				if path, err := c.stage(t.Context(), image, func(int) {}); err == nil || path != "" {
					t.Error("accepted failed download")
				}
			})
		}
		synctest.Wait()
		close(release)
		s.workers.Wait()
		if files, err := os.ReadDir(c.imageDir); err != nil || len(files) != 0 {
			t.Fatal("kept unverified image", files, err)
		}
		if _, err := c.stage(t.Context(), image, func(int) {}); err != nil || requests.Load() != 2 {
			t.Fatal("retry did not fetch a fresh image", err)
		}
	})
}

func TestCleanImagesAtStartupAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache(t.TempDir(), nil)
		for _, dir := range []string{c.printDir, c.imageDir} {
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "buddy-folder.bbf"), 0700); err != nil {
				t.Fatal(err)
			}
			for name, age := range map[string]time.Duration{
				"buddy-123.bbf": 25 * time.Hour, "buddy-456.bbf": 24 * time.Hour, "buddy-789.bbf": 23 * time.Hour,
				"unrelated.bbf": 48 * time.Hour, "buddy-123.txt": 48 * time.Hour, "buddy-folder.bbf": 48 * time.Hour,
			} {
				path := filepath.Join(dir, name)
				if name != "buddy-folder.bbf" {
					if err := os.WriteFile(path, []byte(sample), 0600); err != nil {
						t.Fatal(err)
					}
				}
				ts := time.Now().Add(-age)
				if err := os.Chtimes(path, ts, ts); err != nil {
					t.Fatal(err)
				}
			}
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go c.cleanImages(ctx)
		check := func(want string) {
			t.Helper()
			synctest.Wait()
			for _, dir := range []string{c.printDir, c.imageDir} {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				if strings.Join(names, " ") != want {
					t.Fatalf("%s contains %v, want %s", dir, names, want)
				}
			}
		}
		check("buddy-123.txt buddy-456.bbf buddy-789.bbf buddy-folder.bbf unrelated.bbf")
		time.Sleep(time.Hour + 2*time.Second)
		check("buddy-123.txt buddy-folder.bbf unrelated.bbf")
	})
}

func TestSweepSkipsSymlinks(t *testing.T) {
	c := newCache(t.TempDir(), nil)
	if err := os.Mkdir(c.printDir, 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	target := filepath.Join(outside, "buddy-123.bbf")
	if err := os.WriteFile(target, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(c.printDir, "buddy-456.bbf")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outside, c.imageDir); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(25 * time.Hour)
	next := now.Add(imageLifetime)
	for _, dir := range []string{c.printDir, c.imageDir} {
		if err := c.sweep(dir, now, &next); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{target, link, c.imageDir} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
	}
}
