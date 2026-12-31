package forgejotest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
)

const (
	pullAttempts = 2
	pullTimeout  = 3 * time.Minute
)

// mirrors maps a registry path to the path that has the same images.
var mirrors = map[string]string{
	"codeberg.org/forgejo/":     "data.forgejo.org/forgejo/",
	"code.forgejo.org/forgejo/": "data.forgejo.org/forgejo/",
}

// candidates returns the image and then the same image in the mirror.
func candidates(image string) []string {
	for prefix, mirror := range mirrors {
		if rest, ok := strings.CutPrefix(image, prefix); ok {
			return []string{image, mirror + rest}
		}
	}
	return []string{image}
}

// ensureImage makes sure that the image is on this computer and returns the name
// that works.
func ensureImage(ctx context.Context, image string) (string, error) {
	docker, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = docker.Close() }()

	names := candidates(image)
	for _, name := range names {
		if _, err := docker.ImageInspect(ctx, name); err == nil {
			return name, nil
		}
	}

	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return "", err
	}
	defer func() { _ = provider.Close() }()

	var failures []error
	for _, name := range names {
		for range pullAttempts {
			pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
			err := provider.PullImage(pullCtx, name)
			cancel()
			// PullImage does not report an error in the middle of a download.
			if err == nil {
				_, err = docker.ImageInspect(ctx, name)
			}
			if err == nil {
				return name, nil
			}
			failures = append(failures, fmt.Errorf("pull %s: %w", name, err))
		}
	}
	return "", errors.Join(failures...)
}
