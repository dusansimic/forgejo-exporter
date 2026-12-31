// Package release tests the scripts of the release workflow. Without this test
// only a real tag shows which image tags a release moves.
package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// repository makes a git repository with one commit that has all the tags.
func repository(t *testing.T, tags ...string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		// The configuration of the user can ask for signed commits and tags.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.test")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "--quiet")
	git("commit", "--quiet", "--allow-empty", "--message", "first")
	for _, tag := range tags {
		git("tag", tag)
	}
	return dir
}

func TestReleaseTags(t *testing.T) {
	script, err := filepath.Abs("../../scripts/release-tags.sh")
	if err != nil {
		t.Fatal(err)
	}
	released := []string{"v0.1.0", "v0.1.1", "v0.2.0-rc.1", "v0.2.0", "v0.2.1", "v0.10.0", "v1.0.0-rc.1"}

	for name, test := range map[string]struct {
		tag  string
		tags []string
		// want is the output, or empty if the script must fail.
		want string
	}{
		"first release candidate": {
			tag:  "v0.1.0-rc.1",
			tags: []string{"v0.1.0-rc.1"},
			want: "version=0.1.0-rc.1\nminor=\nlatest=false\nignore_tags=\n",
		},
		"first release": {
			tag:  "v0.1.0",
			tags: []string{"v0.1.0-rc.1", "v0.1.0"},
			want: "version=0.1.0\nminor=0.1\nlatest=true\nignore_tags=*-*\n",
		},
		"release candidate above all releases": {
			tag:  "v1.0.0-rc.1",
			tags: released,
			want: "version=1.0.0-rc.1\nminor=\nlatest=false\nignore_tags=\n",
		},
		"newest release, with numbers that do not sort as text": {
			tag:  "v0.10.0",
			tags: released,
			want: "version=0.10.0\nminor=0.10\nlatest=true\nignore_tags=*-*\n",
		},
		"newest release of an old line": {
			tag:  "v0.1.1",
			tags: released,
			want: "version=0.1.1\nminor=0.1\nlatest=false\nignore_tags=*-*\n",
		},
		"old release again": {
			tag:  "v0.2.0",
			tags: released,
			want: "version=0.2.0\nminor=\nlatest=false\nignore_tags=*-*\n",
		},
		"not a version":  {tag: "vnext", tags: released},
		"short version":  {tag: "v1.0", tags: released},
		"build metadata": {tag: "v1.0.0+abc", tags: released},
		"leading zero":   {tag: "v01.0.0", tags: released},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "sh", script, test.tag)
			cmd.Dir = repository(t, test.tags...)
			output, err := cmd.Output()
			switch {
			case test.want == "":
				if err == nil {
					t.Errorf("%s is accepted:\n%s", test.tag, output)
				}
			case err != nil:
				t.Fatal(err)
			case string(output) != test.want:
				t.Errorf("got:\n%swant:\n%s", output, test.want)
			}
		})
	}
}
