package forgejo

import (
	"fmt"
	"regexp"
	"strconv"
)

var versionPattern = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)`)

// Version is the version of a Forgejo instance.
type Version struct {
	Major int
	Minor int
	Patch int
	// Raw is the text that Forgejo sent, for example "17.0.5+gitea-1.22.0".
	Raw string
}

// ParseVersion reads a version string. Only the first three numbers count,
// because the text after them has different forms.
func ParseVersion(s string) (Version, error) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("unknown version string %q", s)
	}
	var numbers [3]int
	for i := range numbers {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, fmt.Errorf("unknown version string %q: %w", s, err)
		}
		numbers[i] = n
	}
	return Version{Major: numbers[0], Minor: numbers[1], Patch: numbers[2], Raw: s}, nil
}
