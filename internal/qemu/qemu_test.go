package qemu

import (
	"strings"
	"testing"
)

func TestScanConvertProgress(t *testing.T) {
	// qemu-img -p updates in place with carriage returns.
	in := "    (0.00/100%)\r    (12.50/100%)\r    (100.00/100%)\r\n"
	var got []float64
	scanConvertProgress(strings.NewReader(in), func(f float64) { got = append(got, f) })

	want := []float64{0, 0.125, 1.0}
	if len(got) != len(want) {
		t.Fatalf("got %d fractions %v, want %v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fraction %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestScanConvertProgressIgnoresNonProgressLines(t *testing.T) {
	in := "some banner\r(42.00/100%)\rnot progress\n"
	var got []float64
	scanConvertProgress(strings.NewReader(in), func(f float64) { got = append(got, f) })
	if len(got) != 1 || got[0] != 0.42 {
		t.Fatalf("want [0.42], got %v", got)
	}
}
