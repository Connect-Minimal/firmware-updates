package firmware

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

const sample = "test firmware"

func example(family, label string) release {
	tag := "v" + label
	name := family + "_firmware_" + label + ".bbf"
	return release{Tag: tag, Assets: []asset{{
		ID: 17, Name: name, State: "uploaded", Size: int64(len(sample)),
		Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(sample))),
	}}}
}

func TestBuddyMappings(t *testing.T) {
	for _, tc := range []struct {
		model, deviceType, family string
		spellings                 []string
	}{
		{"CoreOne", "7.1.0", "COREONE_COREONE+GEN2", []string{"COREONE", "Core One", "core-one", "CoreOne+"}},
		{"CoreOne_INDX", "7.10.0", "COREONE_COREONE+GEN2_INDX", []string{"COREONE_INDX", "Core One-INDX"}},
		{"CoreOneL", "8.1.0", "COREONEL_COREONEL+", []string{"COREONEL", "core one L"}},
		{"CoreOneL_INDX", "8.10.0", "COREONEL+_INDX", []string{"COREONEL_INDX", "Core One L-INDX"}},
		{"MK3.5", "1.3.5", "MK3.5_MK3.5S", []string{"mk35"}},
		{"MK3.5S", "1.3.6", "MK3.5_MK3.5S", []string{"mk3.5_s"}},
		{"MK3.9", "1.3.9", "MK4_MK4S_MK3.9_MK3.9S", []string{"mk39"}},
		{"MK3.9S", "1.3.10", "MK4_MK4S_MK3.9_MK3.9S", []string{"Mk3.9-S"}},
		{"MK4", "1.4.0", "MK4_MK4S_MK3.9_MK3.9S", []string{"mk 4"}},
		{"MK4S", "1.4.1", "MK4_MK4S_MK3.9_MK3.9S", []string{"mk-4s"}},
		{"XL", "3.1.0", "XL_XL+", []string{"xl", " X_L "}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			r := example(tc.family, "9.2.0")
			spellings := []string{tc.model, tc.deviceType, " " + tc.deviceType + " "}
			for _, reported := range append(spellings, tc.spellings...) {
				u, a, ok := latest([]release{r}, reported, "8.0.3+17231")
				if !ok || u.Target != "9.2.0" || a != r.Assets[0] {
					t.Errorf("model %q: expected offer for %q, got %q (ok=%t)", reported, r.Assets[0].Name, a.Name, ok)
				} else if u.Model != reported {
					t.Errorf("offer changed reported model from %q to %q", reported, u.Model)
				}
			}
		})
	}
}

func TestUnknownModel(t *testing.T) {
	// Device codes keep their dots. In particular, 13.1.0 is not 1.3.10.
	for _, model := range []string{
		"", "---", "MINI", "IX", "2.1.0", "4.1.0",
		"13.1.0", "1310", "7-1-0", "7.1.00",
		"CoreOne XL", "CoreOne_INDX2", "MK4SX", "My COREONE",
	} {
		if got := imageFamily(model); got != "" {
			t.Errorf("model %q unexpectedly matched %q", model, got)
		}
	}
}

func TestOfferChanges(t *testing.T) {
	main := example(imageFamily("COREONE"), "9.2.0")
	indx := example(imageFamily("COREONE_INDX"), "9.3.0")
	prior := []release{main, indx}
	replaced := example(imageFamily("COREONE"), "9.2.0")
	replaced.Assets[0].ID++
	if offersChanged(prior, []release{indx, main, example("UNKNOWN", "12.0.0")}) {
		t.Error("reordering or an unsupported image caused an event")
	}
	if !offersChanged(prior, []release{replaced, indx}) {
		t.Error("missed a replacement asset for the same version")
	}
	if !offersChanged(prior, []release{main}) {
		t.Error("missed removal of an INDX-only release")
	}
}

func TestSelection(t *testing.T) {
	family := imageFamily("CoreOne")
	valid := example(family, "9.2.0")
	for _, model := range []string{"COREONE_INDX", "Core One L", "COREONEL_INDX", "MK4", "7.10.0"} {
		if _, _, ok := latest([]release{valid}, model, "8.0.3"); ok {
			t.Errorf("offered to %q", model)
		}
	}
	for _, installed := range []string{"9.2.0+17496", "9.2.1", "10.0.0", "9.2.0", "6.3.9", "8.3", "8.0.3-rc1", "08.0.3", "8.0.3+", "8.1.2+3..4", "unknown"} {
		if _, _, ok := latest([]release{valid}, "COREONE", installed); ok {
			t.Errorf("offered for %q", installed)
		}
	}
	for name, change := range map[string]func(*release){
		"draft":         func(r *release) { r.Draft = true },
		"prerelease":    func(r *release) { r.Prerelease = true },
		"alpha":         func(r *release) { *r = example(family, "9.3.0-alpha") },
		"unfinished":    func(r *release) { r.Assets[0].State = "new" },
		"duplicate":     func(r *release) { r.Assets = append(r.Assets, r.Assets[0]) },
		"no hash":       func(r *release) { r.Assets[0].Digest = "" },
		"wrong release": func(r *release) { r.Tag = "v9.4.0" },
		"too big":       func(r *release) { r.Assets[0].Size = maxImage + 1 },
		"missing ID":    func(r *release) { r.Assets[0].ID = 0 },
		"negative ID":   func(r *release) { r.Assets[0].ID = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			r := example(family, "9.2.0")
			change(&r)
			if _, _, ok := latest([]release{r}, "CoreOne", "8.0.3"); ok {
				t.Fatal("unsafe selection")
			}
		})
	}
	feed := []release{example(family, "9.10.0"), example(imageFamily("CoreOne_INDX"), "10.0.0"), valid}
	if u, _, ok := latest(feed, "CoreOne", "9.1.0"); !ok || u.Target != "9.10.0" {
		t.Fatalf("wrong order: %+v", u)
	}
	if _, _, ok := latest(append(feed, feed[0]), "CoreOne", "9.1.0"); ok {
		t.Fatal("ambiguous release")
	}
}
