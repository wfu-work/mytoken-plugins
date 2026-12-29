package sdui

import "testing"

func TestFormatDurationMs(t *testing.T) {
	cases := []struct {
		ms   float64
		want string
	}{
		{0, "0ms"},
		{-1, "0ms"},
		{0.5, "0.5ms"},
		{223, "223ms"},
		{1000, "1s"},
		{1070, "1.07s"},
		{8083, "8.08s"},
		{15876, "15.88s"},
		{60000, "1min"},
		{90000, "1min 30s"},
		{3600000, "1h"},
		{5400000, "1h 30min"},
	}
	for _, tc := range cases {
		if got := FormatDurationMs(tc.ms); got != tc.want {
			t.Fatalf("FormatDurationMs(%v) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}
