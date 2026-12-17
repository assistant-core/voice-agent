package voice

import (
	"slices"
	"testing"
)

func TestTurnDetector(t *testing.T) {
	type change struct {
		edge edge
		at   int64 // frames
	}
	for name, test := range map[string]struct {
		frames   string // # speech, . silence, - unsure
		replying bool
		want     []change
	}{
		"a turn":                 {"..####................", false, []change{{speechStarted, 2}, {speechStopped, 6}}},
		"a click":                {".##....##.............", false, nil},
		"a short pause":          {"###........###................", false, []change{{speechStarted, 0}, {speechStopped, 14}}},
		"unsure frames keep on":  {"###----------------------", false, []change{{speechStarted, 0}}},
		"a cough over a reply":   {"##########..................", true, nil},
		"speech over a reply":    {"################", true, []change{{speechStarted, 0}}},
		"gaps between syllables": {"########..########", true, []change{{speechStarted, 0}}},
	} {
		d := turnDetector{}
		var got []change
		for _, frame := range test.frames {
			d.position += vadFrame
			p := map[rune]float32{'#': 0.9, '.': 0.1, '-': 0.4}[frame]
			if e, at := d.step(p, test.replying); e == speechStarted || e == speechStopped {
				got = append(got, change{e, at / vadFrame})
			}
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
		}
	}
}

func TestPauses(t *testing.T) {
	d := turnDetector{}
	var got []edge
	for _, frame := range "####......#................" {
		d.position += vadFrame
		if e, _ := d.step(map[rune]float32{'#': 0.9, '.': 0.1}[frame], false); e != noEdge {
			got = append(got, e)
		}
	}
	if want := []edge{speechStarted, speechPaused, speechResumed, speechPaused, speechStopped}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
