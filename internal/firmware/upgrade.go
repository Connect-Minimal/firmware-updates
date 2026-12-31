package firmware

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/event"
)

const flash = "core.command.flash"

func supported(d deviceapi.Device) bool {
	return d.Kind == "printer" && d.Vendor == "Prusa" && !d.Retired &&
		slices.Contains(d.Capabilities, flash) && slices.Contains(d.Capabilities, flash+"#path")
}

func (s *service) ready(ctx context.Context, user, id string, u update) bool {
	d, err := s.devices.Get(ctx, deviceapi.GetParams{ID: id, Principal: user})
	if err != nil || !supported(d) || !d.Connected || d.Dialog != nil || d.Model != u.Model || d.Firmware != u.Installed ||
		(d.Accepts != nil && !slices.Contains(d.Accepts, flash)) {
		return false
	}
	switch string(d.State["/state"]) {
	case `"IDLE"`, `"READY"`:
		return s.allowed(ctx, user, "operate", "device", id) && s.allowed(ctx, user, "configure", "device", id) &&
			s.allowed(ctx, user, "read_storage", "resource_kind", "storage")
	}
	return false
}

func (s *service) hasUSB(ctx context.Context, user, id string, size int64) bool {
	list, err := s.devices.Files(ctx, deviceapi.FilesParams{Principal: user, ID: id})
	if err != nil {
		return false
	}
	for _, drive := range list.Storages {
		if drive.Name == "usb" && strings.TrimRight(drive.Mountpoint, "/") == "/usb" && !drive.ReadOnly &&
			(drive.FreeSpace == nil || *drive.FreeSpace >= size) {
			return true
		}
	}
	return false
}

func allowAssetRedirect(req *http.Request, via []*http.Request) error {
	// The release list shares this client but must never follow a redirect.
	if len(via) != 1 || !strings.HasPrefix(via[0].URL.String(), assetRoot) ||
		req.URL.Scheme != "https" || req.URL.Host != "release-assets.githubusercontent.com" || req.URL.User != nil {
		return errors.New("unexpected redirect")
	}
	req.Header.Del("Referer")
	return nil
}

// Only a validated release asset can reach this function. Stream directly
// into private module storage and expose it to PCL only after verification.
func (c *cache) download(ctx context.Context, a asset, progress func(int)) (string, error) {
	// Build the endpoint from the selected asset ID, ignoring links in the release metadata.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%d", assetRoot, a.ID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", agent)
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || (resp.ContentLength >= 0 && resp.ContentLength != a.Size) {
		return "", errors.New("image unavailable or wrong length")
	}
	dir := filepath.Join(filepath.Dir(c.path), "print")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "buddy-*.bbf")
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	counter := &downloadMeter{total: a.Size, report: progress}
	size, copyErr := io.Copy(io.MultiWriter(file, hash, counter), io.LimitReader(resp.Body, a.Size+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || size != a.Size || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != a.Digest {
		os.Remove(file.Name())
		return "", errors.New("image verification failed")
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

// Only GitHub and the module's private directory are accessed outside a
// user request. The work survives closing a tab but ends with the module.
func (s *service) prepare(j *attempt) {
	ctx, cancel := context.WithTimeout(s.lifetime, 3*time.Minute)
	defer cancel()
	releases, err := s.cache.get(ctx, true)
	if err != nil {
		s.fail(j, "download")
		return
	}
	selection, image, ok := latest(releases, j.selection.Model, j.selection.Installed)
	if !ok || selection != j.selection || image.Size != j.size {
		s.fail(j, "changed")
		return
	}
	file, err := s.cache.download(ctx, image, func(percent int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.jobs[j.id] == j && j.state.Phase == "downloading" {
			j.state.Percent = percent
			s.signal()
		}
	})
	if err != nil {
		s.fail(j, "download")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[j.id] != j || j.state.Phase != "downloading" || ctx.Err() != nil {
		os.Remove(file)
		return
	}
	j.file = file
	j.state.Percent = 100
	j.state.Phase = "ready"
	s.signal()
}

func (s *service) valid(ctx context.Context, j *attempt, phase string) bool {
	rows, _ := s.cache.current()
	u, a, ok := latest(rows, j.selection.Model, j.selection.Installed)
	if !ok || u != j.selection || a.Size != j.size {
		s.fail(j, "changed")
		return false
	}
	if !s.ready(ctx, j.user, j.id, u) || ctx.Err() != nil {
		s.fail(j, "unavailable")
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[j.id] == j && j.state.Phase == phase && time.Now().Before(j.deadline)
}

func (s *service) copyToPrinter(ctx context.Context, j *attempt) {
	if !s.hasUSB(ctx, j.user, j.id, j.size) {
		s.fail(j, "usb")
		return
	}
	// Take the cursor before Send. A settlement can arrive before Send even
	// returns the ID, or between the user closing a tab and reopening PCL.
	cursor := s.checkpoint(ctx, j)
	if cursor == "" {
		s.fail(j, "transfer")
		return
	}
	if !s.valid(ctx, j, "starting") {
		return
	}
	name := filepath.Base(j.file)
	sent, err := s.devices.Send(ctx, deviceapi.SendParams{Principal: j.user, ID: j.id,
		Storage: deviceapi.ModuleDataStorage, Source: name, Path: "usb/" + name, DeleteSource: true})
	if err != nil || sent.TransferID == "" || sent.Path != "usb/"+name {
		s.fail(j, "transfer")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[j.id] != j || j.state.Phase != "starting" {
		return
	}
	j.cursor = cursor
	j.state.Transfer = sent.TransferID
	j.state.Percent = 0
	j.state.Phase = "uploading"
	s.signal()
}

func (s *service) install(ctx context.Context, j *attempt) {
	if !s.delivered(ctx, j) {
		s.fail(j, "transfer")
		return
	}
	path := "usb/" + filepath.Base(j.file)
	listing, err := s.devices.Files(ctx, deviceapi.FilesParams{Principal: j.user, ID: j.id, Path: path})
	if err != nil || listing.Entry == nil || listing.Entry.Folder || listing.Entry.Size != j.size {
		s.fail(j, "transfer")
		return
	}
	if !s.valid(ctx, j, "checking") {
		return
	}

	// Consume the authorization before issuing the irreversible command. If
	// the reply is lost, only a version observation can confirm success.
	s.mu.Lock()
	if s.jobs[j.id] != j || j.state.Phase != "checking" || !time.Now().Before(j.deadline) || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	j.state.Phase = "installing"
	s.limitLocked(j, restartLimit)
	s.mu.Unlock()
	s.signal()
	result, err := s.devices.Command(ctx, deviceapi.CommandParams{Principal: j.user, ID: j.id, Verb: flash, Args: map[string]string{"path": path}})
	if err != nil {
		if ctx.Err() == nil {
			s.fail(j, "flash")
		}
		return
	}
	if !result.OK || len(result.Ignored) > 0 || len(result.Substituted) > 0 {
		s.fail(j, "flash")
		return
	}
	s.signal()
}

func (j *attempt) subscription() busapi.SubscribeParams {
	return busapi.SubscribeParams{Principal: j.user, Origins: []string{"device:" + j.id}, IntervalMS: 100}
}

func (s *service) checkpoint(ctx context.Context, j *attempt) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var cursor string
	// Include telemetry to obtain a cursor even when an idle printer's
	// durable state has not changed. A resync before Send is a fresh baseline.
	err := s.subscribe(ctx, j.subscription(), func(w busapi.Window) error {
		if w.Cursor != "" {
			cursor = w.Cursor
			cancel()
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		return ""
	}
	return cursor
}

// Browser events and history only wake this route. Re-read PCL's durable
// receipt independently, failing closed on lost continuity or partial bytes.
func (s *service) delivered(ctx context.Context, j *attempt) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	params := j.subscription()
	params.Types = []string{event.TypeDeviceTransferSettled}
	params.Resume = j.cursor
	var delivered, lost bool
	err := s.subscribe(ctx, params, func(w busapi.Window) error {
		if w.Resync {
			lost = true
			cancel()
			return nil
		}
		for _, raw := range w.Events {
			var envelope event.Envelope
			var receipt event.TransferSettled
			if json.Unmarshal(raw, &envelope) == nil && envelope.Type == event.TypeDeviceTransferSettled &&
				json.Unmarshal(envelope.Data, &receipt) == nil && receipt.TransferID == j.state.Transfer {
				delivered = receipt.State == event.TransferDone && receipt.BytesTotal == j.size && receipt.BytesSent == j.size
				cancel()
				break
			}
		}
		return nil
	})
	return delivered && !lost && (err == nil || errors.Is(err, context.Canceled))
}
