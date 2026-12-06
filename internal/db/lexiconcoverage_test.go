package db

import (
	"errors"
	"testing"
)

// CleanBookDir is what makes `--book "/b/Ok/"` read /b/Ok instead of the
// empty byte range ['/b/Ok//', '/b/Ok/0') (CONTRACT §2.21 "Coverage").
func TestCleanBookDir(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		bad      bool
	}{
		{in: "", want: ""},
		{in: "   ", want: ""},
		{in: "/b/Ok", want: "/b/Ok"},
		{in: "/b/Ok/", want: "/b/Ok"},
		{in: " /b//Ok/ ", want: "/b/Ok"},
		{in: "/b/Ok/./", want: "/b/Ok"},
		{in: "/b/Ok/Disc 2/..", want: "/b/Ok"},
		{in: "/", bad: true},
		{in: "//", bad: true},
		{in: "b/Ok", bad: true},
		{in: "./b/Ok", bad: true},
		{in: "B0029Z9OBM", bad: true},
	} {
		got, err := CleanBookDir(tc.in)
		if tc.bad {
			if !errors.Is(err, ErrInvalidBookDir) {
				t.Errorf("CleanBookDir(%q) = %q, %v; want ErrInvalidBookDir", tc.in, got, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("CleanBookDir(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}
