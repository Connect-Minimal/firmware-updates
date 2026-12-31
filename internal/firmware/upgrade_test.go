package firmware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/event"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

const (
	caller    = "user:test"
	printerID = "demo"
)

type simulator struct {
	t                                                                  *testing.T
	dir                                                                string
	d                                                                  deviceapi.Device
	deny                                                               string
	noUSB, wrongSize, alreadyPresent, busyAfterCopy, refuse, noRestart bool
	images, commands                                                   int
	sent                                                               deviceapi.SendParams
	settled                                                            event.TransferSettled
}

func (p *simulator) check(user, id string) {
	p.t.Helper()
	if user != caller || id != printerID {
		p.t.Fatal("wrong principal or printer")
	}
}
func (p *simulator) Check(_ context.Context, q accessapi.CheckParams) (accessapi.Decision, error) {
	if q.Subject != caller {
		p.t.Fatal("missing caller")
	}
	return accessapi.Decision{Allowed: q.Action != p.deny}, nil
}
func (p *simulator) List(_ context.Context, q deviceapi.ListParams) (deviceapi.Page, error) {
	if q.Principal != caller {
		p.t.Fatal("missing caller")
	}
	return deviceapi.Page{Total: 1, Items: []deviceapi.Device{p.d}}, nil
}
func (p *simulator) Get(_ context.Context, q deviceapi.GetParams) (deviceapi.Device, error) {
	p.check(q.Principal, q.ID)
	return p.d, nil
}
func (p *simulator) Files(_ context.Context, q deviceapi.FilesParams) (deviceapi.Listing, error) {
	p.check(q.Principal, q.ID)
	if q.Path == "" {
		return deviceapi.Listing{Storages: []deviceapi.Storage{{Mountpoint: "/usb/", Name: "usb", ReadOnly: p.noUSB}}}, nil
	}
	if q.Path != p.sent.Path {
		p.t.Fatal("wrong image checked")
	}
	size := int64(len(sample))
	if p.wrongSize {
		size++
	}
	return deviceapi.Listing{Entry: &deviceapi.File{Path: q.Path, Size: size}}, nil
}
func (p *simulator) Send(_ context.Context, q deviceapi.SendParams) (deviceapi.Sent, error) {
	p.check(q.Principal, q.ID)
	p.sent = q
	data, err := os.ReadFile(filepath.Join(p.dir, "print", q.Source))
	if err != nil || string(data) != sample || q.Storage != deviceapi.ModuleDataStorage || !q.DeleteSource || q.Path != "usb/"+q.Source {
		p.t.Fatal("wrong staging file")
	}
	if p.alreadyPresent {
		return deviceapi.Sent{Path: q.Path}, nil
	}
	if p.busyAfterCopy {
		p.d.State["/state"] = json.RawMessage(`"PRINTING"`)
	}
	return deviceapi.Sent{Path: q.Path, TransferID: "copy"}, nil
}
func (p *simulator) Command(_ context.Context, q deviceapi.CommandParams) (deviceapi.Result, error) {
	p.check(q.Principal, q.ID)
	if q.Verb != flash || q.Args["path"] != p.sent.Path || !strings.HasSuffix(p.sent.Path, ".bbf") {
		p.t.Fatal("wrong command or path")
	}
	p.commands++
	if !p.noRestart && !p.refuse {
		p.d.Firmware = "9.2.0+17496"
	}
	return deviceapi.Result{OK: !p.refuse}, nil
}

func fixture(t *testing.T) (*service, *simulator, update) {
	t.Helper()
	p := &simulator{t: t, dir: t.TempDir(), d: deviceapi.Device{ID: printerID, Vendor: "Prusa", Kind: "printer", Model: "COREONE", Firmware: "8.0.3+17231",
		Connected: true, State: map[string]json.RawMessage{"/state": json.RawMessage(`"IDLE"`)}, Capabilities: []string{flash, flash + "#path"}, Accepts: []string{flash}},
		settled: event.TransferSettled{TransferID: "copy", State: event.TransferDone, BytesSent: int64(len(sample)), BytesTotal: int64(len(sample))}}
	r := example("COREONE_COREONE+GEN2", "9.2.0")
	c := newCache(p.dir, &http.Client{CheckRedirect: allowAssetRedirect, Transport: transport(func(req *http.Request) *http.Response {
		if req.Method != http.MethodGet || req.URL.String() != "https://api.github.com/repos/prusa3d/Prusa-Firmware-Buddy/releases/assets/17" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Accept") != "application/octet-stream" || req.Header.Get("User-Agent") != agent {
			t.Fatalf("unexpected asset headers: %v", req.Header)
		}
		p.images++
		return reply(200, sample)
	})})
	future := time.Now().Add(time.Hour)
	c.data = snapshot{Body: []release{r}, Next: future, Earliest: future}
	s := &service{cache: c, devices: p, access: p, lifetime: t.Context(), changed: make(chan struct{}, 1)}
	s.subscribe = func(ctx context.Context, params busapi.SubscribeParams, apply func(busapi.Window) error) error {
		if params.Principal != caller || len(params.Origins) != 1 || params.Origins[0] != "device:"+printerID {
			t.Fatal("wrong subscription")
		}
		if params.Resume == "" {
			if p.sent.Path != "" {
				t.Fatal("subscribed after sending")
			}
			return apply(busapi.Window{Cursor: "checkpoint"})
		}
		if params.Resume != "checkpoint" || len(params.Types) != 1 || params.Types[0] != event.TypeDeviceTransferSettled {
			t.Fatal("did not replay from the copy checkpoint")
		}
		frame := func(receipt event.TransferSettled) json.RawMessage {
			data, _ := json.Marshal(receipt)
			raw, _ := json.Marshal(event.Envelope{Type: event.TypeDeviceTransferSettled, Data: data})
			return raw
		}
		return apply(busapi.Window{Events: []json.RawMessage{frame(event.TransferSettled{TransferID: "other", State: event.TransferDone}), frame(p.settled)}})
	}
	t.Cleanup(func() { s.workers.Wait(); s.close() })
	u, _, _ := latest(c.data.Body, p.d.Model, p.d.Firmware)
	return s, p, u
}

func TestListingUsesLocalCatalogOnly(t *testing.T) {
	s, _, want := fixture(t)
	// Even when the refresh deadline just passed, the worker owns the fetch.
	s.cache.data.Next = time.Time{}
	s.cache.data.Earliest = time.Time{}
	s.cache.client.Transport = transport(func(*http.Request) *http.Response {
		t.Fatal("listing offers contacted GitHub")
		return nil
	})
	req, err := (routesapi.Request{Method: "GET", Path: "/updates", Principal: caller}).HTTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.list(w, req)
	var offers map[string]update
	if json.Unmarshal(w.Body.Bytes(), &offers) != nil || offers[printerID] != want {
		t.Fatal("missing cached offer")
	}
}

func TestUpgrade(t *testing.T) {
	s, p, u := fixture(t)
	req, err := (routesapi.Request{Method: "GET", Path: "/updates", Principal: caller}).HTTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.list(w, req)
	var offers map[string]update
	if json.Unmarshal(w.Body.Bytes(), &offers) != nil || offers[printerID] != u || u.Model != p.d.Model || p.images != 0 {
		t.Fatal("incorrect list or eager download")
	}
	if failure := runUpgrade(t, s, u); failure != "" || p.commands != 1 || p.images != 1 {
		t.Fatalf("failed upgrade: %q", failure)
	}
	if _, err = os.Stat(filepath.Join(p.dir, "print", p.sent.Source)); !os.IsNotExist(err) {
		t.Fatal("staged image left behind")
	}
}

func TestUpgradeStopsBeforeFlash(t *testing.T) {
	for name, change := range map[string]func(*simulator, *update){
		"stale selection":      func(_ *simulator, u *update) { u.AssetID++ },
		"model changed":        func(p *simulator, _ *update) { p.d.Model = "COREONE_INDX" },
		"device changed":       func(p *simulator, _ *update) { p.d.Firmware = "9.2.0" },
		"no permission":        func(p *simulator, _ *update) { p.deny = "configure" },
		"no storage access":    func(p *simulator, _ *update) { p.deny = "read_storage" },
		"no USB":               func(p *simulator, _ *update) { p.noUSB = true },
		"offline":              func(p *simulator, _ *update) { p.d.Connected = false },
		"busy":                 func(p *simulator, _ *update) { p.d.State["/state"] = json.RawMessage(`"PRINTING"`) },
		"no flash":             func(p *simulator, _ *update) { p.d.Accepts = []string{} },
		"busy during transfer": func(p *simulator, _ *update) { p.busyAfterCopy = true },
		"cancelled":            func(p *simulator, _ *update) { p.settled.State = event.TransferCancelled },
		"partial":              func(p *simulator, _ *update) { p.settled.BytesSent-- },
		"other transfer":       func(p *simulator, _ *update) { p.settled.TransferID = "other" },
		"wrong size":           func(p *simulator, _ *update) { p.wrongSize = true },
		"already present":      func(p *simulator, _ *update) { p.alreadyPresent = true },
	} {
		t.Run(name, func(t *testing.T) {
			s, p, u := fixture(t)
			change(p, &u)
			if code := runUpgrade(t, s, u); code == "" || p.commands != 0 {
				t.Fatal("unsafe flash")
			}
			if p.sent.Path == "" && p.images != 0 {
				t.Fatal("downloaded before preflight")
			}
		})
	}
}

func TestConcurrentUpgradeRejected(t *testing.T) {
	s, p, u := fixture(t)
	request(t, s, caller, "POST", "/upgrade/demo", u, 202)
	s.workers.Wait()
	request(t, s, caller, "POST", "/upgrade/demo", u, 409)
	if p.commands != 0 || p.images != 1 {
		t.Fatal("duplicate upgrade")
	}
}

func TestFlashDoesNotImplySuccess(t *testing.T) {
	s, p, u := fixture(t)
	p.refuse = true
	if code := runUpgrade(t, s, u); code != "flash" {
		t.Fatal(code)
	}
	synctest.Test(t, func(t *testing.T) {
		s, p, u := fixture(t)
		p.noRestart = true
		if phase := runUpgrade(t, s, u); phase != "installing" {
			t.Fatal(phase)
		}
		p.d.Connected = false
		if state := readStatus(t, s); state.Phase != "waiting" {
			t.Fatal(state)
		}
		p.d.Connected = true
		time.Sleep(restartLimit + time.Second)
		if state := readStatus(t, s); state.Failure != "unverified" || p.commands != 1 {
			t.Fatal(state)
		}
	})
}

func TestFailedDownloadStopsBeforeTransfer(t *testing.T) {
	for name, response := range map[string]*http.Response{
		"empty":        reply(http.StatusOK, ""),
		"bad digest":   reply(http.StatusOK, strings.Repeat("a", len(sample))),
		"oversized":    reply(http.StatusOK, sample+"!"),
		"missing":      reply(http.StatusNotFound, ""),
		"rate limited": reply(http.StatusTooManyRequests, "", "Retry-After", "60"),
	} {
		t.Run(name, func(t *testing.T) {
			s, p, u := fixture(t)
			s.cache.client.Transport = transport(func(*http.Request) *http.Response { return response })
			if code := runUpgrade(t, s, u); code != "download" || p.sent.Path != "" || p.commands != 0 {
				t.Fatal("failed download did not stop the upgrade")
			}
		})
	}
}

func TestAssetRedirect(t *testing.T) {
	s, p, u := fixture(t)
	// Only the ID should determine the request, even if metadata includes other links.
	image := &s.cache.data.Body[0].Assets[0]
	if err := json.Unmarshal([]byte(`{"id":42,"url":"https://example.com/asset","browser_download_url":"https://example.com/file"}`), image); err != nil {
		t.Fatal(err)
	}
	u.AssetID = 42
	const target = "https://release-assets.githubusercontent.com/asset?signature=abc"
	var requests int
	s.cache.client.Transport = transport(func(req *http.Request) *http.Response {
		requests++
		switch req.URL.String() {
		case "https://api.github.com/repos/prusa3d/Prusa-Firmware-Buddy/releases/assets/42":
			return reply(http.StatusFound, "", "Location", target)
		case target:
			if req.Referer() != "" || req.Header.Get("User-Agent") != agent {
				t.Fatalf("unexpected redirect headers: %v", req.Header)
			}
			return reply(http.StatusOK, sample)
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return nil
		}
	})
	if code := runUpgrade(t, s, u); code != "" || requests != 2 || p.commands != 1 {
		t.Fatalf("redirected upgrade: code=%q requests=%d commands=%d", code, requests, p.commands)
	}
}

func TestRejectUnexpectedRedirects(t *testing.T) {
	const target = "https://release-assets.githubusercontent.com/asset"
	download := []*http.Request{httptest.NewRequest("GET", assetRoot+"17", nil)}
	catalog := []*http.Request{httptest.NewRequest("GET", releasesURL, nil)}
	secondHop := append(download, httptest.NewRequest("GET", target, nil))
	for _, tc := range []struct {
		name string
		via  []*http.Request
		to   string
	}{
		{"release list", catalog, target},
		{"second hop", secondHop, target},
		{"insecure", download, "http://release-assets.githubusercontent.com/asset"},
		{"user info", download, "https://user@release-assets.githubusercontent.com/asset"},
		{"other port", download, "https://release-assets.githubusercontent.com:8443/asset"},
		{"lookalike", download, "https://release-assets.githubusercontent.com.example.com/asset"},
		{"browser download", download, "https://github.com/file.bbf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allowAssetRedirect(httptest.NewRequest("GET", tc.to, nil), tc.via) == nil {
				t.Fatalf("allowed redirect to %s", tc.to)
			}
		})
	}
}

func TestOpenAPI(t *testing.T) {
	if _, err := routesapi.ParseFragment(spec); err != nil {
		t.Fatal(err)
	}
}
