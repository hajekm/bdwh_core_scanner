package workers

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	keyShift = 0x02
	keyEnter = 40
)

// Key codes of the characters the tests type
var keyOf = map[rune][2]byte{ // code, modifiers
	'0': {39, 0}, '1': {30, 0}, '2': {31, 0}, '3': {32, 0}, '4': {33, 0}, '8': {37, 0},
	'A': {4, keyShift}, 'C': {6, keyShift}, 'Z': {29, keyShift}, '|': {49, keyShift}, '.': {55, 0}, '-': {45, 0},
}

func report(mod byte, keys ...byte) []byte {
	r := make([]byte, 8)
	r[0] = mod
	copy(r[2:], keys)
	return r
}

// typeText sends each character as a press and a release, as the scanner does, then Enter
func typeText(t *testing.T, d *scanDecoder, text string, at time.Time) []string {
	t.Helper()
	var out []string
	for _, c := range text {
		k, ok := keyOf[c]
		if !ok {
			t.Fatalf("no key for %q", c)
		}
		got, _ := d.feed(report(k[1], k[0]), at)
		out = append(out, got...)
		got, _ = d.feed(report(0), at)
		out = append(out, got...)
		at = at.Add(time.Millisecond)
	}
	got, _ := d.feed(report(0, keyEnter), at)
	out = append(out, got...)
	d.feed(report(0), at)
	return out
}

func TestDecoderTypesALine(t *testing.T) {
	var d scanDecoder
	got := typeText(t, &d, "ZC|1440|8.0-AA", time.Now())
	if len(got) != 1 || got[0] != "ZC|1440|8.0-AA" {
		t.Fatalf("got %q", got)
	}
}

// Several new keys in one report are all typed; a key held across reports only once
func TestDecoderReadsEveryKeyOfAReport(t *testing.T) {
	var d scanDecoder
	now := time.Now()
	d.feed(report(0, 30, 31, 32), now) // 1 2 3 at once
	d.feed(report(0, 31, 32, 33), now) // 2 and 3 still down, 4 new
	got, _ := d.feed(report(0, keyEnter), now)
	if len(got) != 1 || got[0] != "1234" {
		t.Fatalf("got %q", got)
	}
}

// A read that broke off without Enter is dropped, not glued to the front of the next scan
func TestDecoderDropsAnUnfinishedScan(t *testing.T) {
	var d scanDecoder
	start := time.Now()
	for _, k := range []byte{30, 0, 39, 0, 31, 0} { // "102", then the read breaks off
		d.feed(report(0, k), start)
	}
	if partial := d.expire(start.Add(scanGap / 2)); partial != "" {
		t.Fatalf("dropped too early: %q", partial)
	}

	next := start.Add(2 * time.Second)
	_, dropped := d.feed(report(0, 33), next)
	if dropped != "102" {
		t.Fatalf("dropped %q", dropped)
	}
	d.feed(report(0), next)
	got, _ := d.feed(report(0, keyEnter), next)
	if len(got) != 1 || got[0] != "4" {
		t.Fatalf("got %q", got)
	}

	// Dropped on a read timeout too, while nothing else comes
	d.feed(report(0, 30), next)
	if partial := d.expire(next.Add(time.Second)); partial != "1" {
		t.Fatalf("expired %q", partial)
	}
}

// A port is the same scanner on every start; the bottom one keeps the ID it already had as a fallback
func TestPortIDsAreStable(t *testing.T) {
	if PortID("/dev/scanner_bottom") != uuid.MustParse("7dc8ed2e-7da6-57b9-be27-1288656cc1db") {
		t.Fatal("bottom port ID changed")
	}
	if PortID(ScannerPorts[0].Link) == PortID(ScannerPorts[1].Link) {
		t.Fatal("ports share an ID")
	}
	if !isPortID(PortID("/dev/scanner_top")) || isPortID(uuid.MustParse("9602b1b7-b4d7-58aa-834a-e33c38e7b922")) {
		t.Fatal("isPortID")
	}
}
