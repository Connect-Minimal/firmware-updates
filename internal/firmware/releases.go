package firmware

import (
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

const (
	releasesAPI     = "https://api.github.com/repos/prusa3d/Prusa-Firmware-Buddy/releases"
	releasesURL     = releasesAPI + "?per_page=30"
	assetRoot       = releasesAPI + "/assets/"
	maxImage        = 32 << 20
	minimumFirmware = "6.4.0" // PCL's xBuddy WebSocket floor
)

// PCL v0.1.0-beta.4 internal/printer/profile/profiles.json, device_type_id.
// MINI requires a language choice and iX has no verified image.
var buddyDeviceTypes = map[string]string{
	"7.1.0":  "CoreOne",
	"7.10.0": "CoreOne_INDX",
	"8.1.0":  "CoreOneL",
	"8.10.0": "CoreOneL_INDX",
	"1.3.5":  "MK3.5",
	"1.3.6":  "MK3.5S",
	"1.3.9":  "MK3.9",
	"1.3.10": "MK3.9S",
	"1.4.0":  "MK4",
	"1.4.1":  "MK4S",
	"3.1.0":  "XL",
}

// Match device codes exactly and fold only model names, as PCL does.
// Keep the original spelling in the offer for the UI and upgrade checks.
func imageFamily(model string) string {
	if name, ok := buddyDeviceTypes[strings.TrimSpace(model)]; ok {
		model = name
	}
	switch connectorapi.FoldModel(model) {
	case "coreone":
		return "COREONE_COREONE+GEN2"
	case "coreoneindx":
		return "COREONE_COREONE+GEN2_INDX"
	case "coreonel":
		return "COREONEL_COREONEL+"
	case "coreonelindx":
		return "COREONEL+_INDX"
	case "mk35", "mk35s":
		return "MK3.5_MK3.5S"
	case "mk39", "mk39s", "mk4", "mk4s":
		return "MK4_MK4S_MK3.9_MK3.9S"
	case "xl":
		return "XL_XL+"
	}
	return ""
}

type version [3]int

var stable = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

func parseVersion(label string) (version, bool) {
	var v version
	m := stable.FindStringSubmatch(label)
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.ParseUint(m[i+1], 10, 31)
		if err != nil {
			return version{}, false
		}
		v[i] = int(n)
	}
	return v, true
}

type release struct {
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []asset `json:"assets"`
}

type asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

func (a asset) valid() bool {
	digest, ok := strings.CutPrefix(a.Digest, "sha256:")
	if !ok || len(digest) != 64 || a.ID <= 0 || a.State != "uploaded" || a.Size <= 0 || a.Size > maxImage {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

type update struct {
	Model     string `json:"model"`
	Installed string `json:"installed"`
	Target    string `json:"target"`
	AssetID   int64  `json:"assetId"`
	Digest    string `json:"digest"`
}

// Compare the best stable offer for each supported model without reading
// anyone's fleet. Release notes, ordering and prereleases do not affect it.
func offersChanged(before, after []release) bool {
	for _, model := range buddyDeviceTypes {
		old, _, had := latest(before, model, minimumFirmware)
		now, _, has := latest(after, model, minimumFirmware)
		if had != has || (has && old != now) {
			return true
		}
	}
	return false
}

// Some stable tags cover only INDX or XL. Pick the highest matching
// release, independent of publication order. Ties must not select an image.
func latest(releases []release, model, installed string) (update, asset, bool) {
	family := imageFamily(model)
	current, ok := parseVersion(installed)
	floor, _ := parseVersion(minimumFirmware)
	if family == "" || !ok || slices.Compare(current[:], floor[:]) < 0 {
		return update{}, asset{}, false
	}
	best := current
	var chosen update
	var image asset
	matches := 0
	for _, r := range releases {
		label, tagged := strings.CutPrefix(r.Tag, "v")
		v, ok := parseVersion(label)
		if !tagged || !ok || r.Draft || r.Prerelease || slices.Compare(v[:], current[:]) <= 0 {
			continue
		}
		for _, a := range r.Assets {
			if a.Name != family+"_firmware_"+label+".bbf" {
				continue
			}
			switch slices.Compare(v[:], best[:]) {
			case -1:
				continue
			case 1:
				best = v
				matches = 0
			}
			matches++
			image = a
			chosen = update{model, installed, label, a.ID, a.Digest}
		}
	}
	return chosen, image, matches == 1 && image.valid()
}
