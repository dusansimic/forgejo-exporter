package forgejo

import (
	"strings"
	"testing"
)

func TestParseVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    Version
		wantErr bool
	}{
		{in: "17.0.5+gitea-1.22.0", want: Version{Major: 17, Minor: 0, Patch: 5}},
		{in: "15.0.15+gitea-1.22.0", want: Version{Major: 15, Minor: 0, Patch: 15}},
		{in: "18.0.0-dev-447-028734c00e+gitea-1.22.0", want: Version{Major: 18}},
		{in: "v1.2.3", want: Version{Major: 1, Minor: 2, Patch: 3}},
		{in: "", wantErr: true},
		{in: "17.0", wantErr: true},
		{in: "dev-17.0.5", wantErr: true},
		{in: "99999999999999999999.0.0", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := ParseVersion(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseVersion(%q) = %+v, want an error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseVersion(%q): %v", tt.in, err)
			}
			want := tt.want
			want.Raw = tt.in
			if got != want {
				t.Errorf("ParseVersion(%q) = %+v, want %+v", tt.in, got, want)
			}
		})
	}
}

func FuzzParseVersion(f *testing.F) {
	f.Add("17.0.5+gitea-1.22.0")
	f.Add("18.0.0-dev-447-028734c00e+gitea-1.22.0")
	f.Add("v0.0.0")
	f.Add("1..2")

	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseVersion(s)
		if err != nil {
			return
		}
		if v.Raw != s || v.Major < 0 || v.Minor < 0 || v.Patch < 0 {
			t.Errorf("ParseVersion(%q) = %+v", s, v)
		}
		if !strings.Contains(s, ".") {
			t.Errorf("ParseVersion(%q) accepted a text with no dot", s)
		}
	})
}
