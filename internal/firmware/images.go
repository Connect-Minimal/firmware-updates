package firmware

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	imageLifetime = 24 * time.Hour
	imagePattern  = "buddy-*.bbf"
)

var errInvalidImage = errors.New("image verification failed")

type imageFetch struct {
	done chan struct{}
	err  error
}

// Only validated assets reach stage. Share the fetch, never the file PCL
// deletes when a printer's transfer settles.
func (c *cache) stage(ctx context.Context, a asset, progress func(int)) (file string, err error) {
	name := fmt.Sprintf("buddy-%d-%s.bbf", a.ID, strings.TrimPrefix(a.Digest, "sha256:"))
	path := filepath.Join(c.imageDir, name)
	c.fileMu.Lock()
	if pending := c.pending[path]; pending != nil {
		c.fileMu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-pending.done:
			if pending.err != nil {
				return "", pending.err
			}
			return c.stageCached(path, a)
		}
	}
	fetch := &imageFetch{done: make(chan struct{})}
	c.pending[path] = fetch
	c.fileMu.Unlock()
	defer func() {
		c.fileMu.Lock()
		fetch.err = err
		delete(c.pending, path)
		close(fetch.done)
		c.fileMu.Unlock()
	}()

	file, err = c.stageCached(path, a)
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errInvalidImage) {
		return file, err
	}
	if err := c.download(ctx, a, path, progress); err != nil {
		return "", err
	}
	return c.stageCached(path, a)
}

func (c *cache) stageCached(path string, a asset) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != a.Size || !c.now().Before(info.ModTime().Add(imageLifetime)) {
		return "", errInvalidImage
	}
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	return writeImage(c.printDir, a, src)
}

func (c *cache) download(ctx context.Context, a asset, path string, progress func(int)) error {
	// Build the endpoint from the selected asset ID, ignoring links in the release metadata.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%d", assetRoot, a.ID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", agent)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || (resp.ContentLength >= 0 && resp.ContentLength != a.Size) {
		return errors.New("image unavailable or wrong length")
	}
	counter := &downloadMeter{total: a.Size, report: progress}
	tmp, err := writeImage(c.imageDir, a, io.TeeReader(resp.Body, counter))
	if err != nil {
		return err
	}
	// The sweep must never remove a replacement based on the old file's age.
	c.fileMu.Lock()
	err = os.Rename(tmp, path)
	c.fileMu.Unlock()
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// Check the bytes as they are written, both on download and on every use.
func writeImage(dir string, a asset, src io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, imagePattern)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(src, a.Size+1))
	err = errors.Join(err, file.Close())
	if err == nil && (size != a.Size || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != a.Digest) {
		err = errInvalidImage
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

type downloadMeter struct {
	received, total int64
	percent         int
	report          func(int)
}

func (m *downloadMeter) Write(p []byte) (int, error) {
	m.received += int64(len(p))
	// Reserve 100% for the verified image.
	if percent := min(99, int(m.received*100/m.total)); percent > m.percent {
		m.percent = percent
		m.report(percent)
	}
	return len(p), nil
}

// Sweep at startup and when the oldest remaining image expires. A file
// created after a sweep cannot expire before the next one.
func (c *cache) cleanImages(ctx context.Context) {
	for ctx.Err() == nil {
		now := c.now()
		next := now.Add(imageLifetime)
		for _, dir := range []string{c.printDir, c.imageDir} {
			if err := c.sweep(dir, now, &next); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("cannot scan firmware files: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(c.now()) + time.Second):
		}
	}
}

func (c *cache) sweep(dir string, now time.Time, next *time.Time) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return err
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if ok, _ := filepath.Match(imagePattern, entry.Name()); !ok {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			expires := info.ModTime().Add(imageLifetime)
			if expires.Before(now) {
				err = os.Remove(filepath.Join(dir, entry.Name()))
			} else if expires.Before(*next) {
				*next = expires
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("cannot clean firmware file: %v", err)
		}
	}
	return nil
}
