// Package forgejotest starts Forgejo and a real runner in containers. The
// integration tests and the end-to-end tests use it.
package forgejotest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// versionEnv selects the Forgejo version of a test run.
const versionEnv = "FORGEJO_VERSION"

// Version is one entry of test/versions.json.
type Version struct {
	Name     string `json:"name"`
	Image    string `json:"image"`
	Required bool   `json:"required"`
}

// RepoRoot returns the directory that contains go.mod. It starts at the working
// directory, which for a test is the directory of the package.
func RepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod in the working directory or above it")
		}
		dir = parent
	}
}

// Versions reads test/versions.json.
func Versions() ([]Version, error) {
	root, err := RepoRoot()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(filepath.Join(root, "test", "versions.json"))
	if err != nil {
		return nil, err
	}
	var versions []Version
	if err := json.Unmarshal(content, &versions); err != nil {
		return nil, fmt.Errorf("test/versions.json: %w", err)
	}
	return versions, nil
}

// SelectedVersion returns the version that FORGEJO_VERSION names. Without that
// variable it returns the first required version.
func SelectedVersion() (Version, error) {
	versions, err := Versions()
	if err != nil {
		return Version{}, err
	}
	name := os.Getenv(versionEnv)
	for _, v := range versions {
		if v.Name == name || (name == "" && v.Required) {
			return v, nil
		}
	}
	return Version{}, fmt.Errorf("test/versions.json has no version for %s=%q", versionEnv, name)
}
