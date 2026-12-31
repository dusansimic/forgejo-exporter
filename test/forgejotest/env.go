package forgejotest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
)

const (
	// logDirEnv is the directory for the container logs of a failed test run.
	logDirEnv    = "TEST_LOG_DIR"
	setupTimeout = 8 * time.Minute
	stopTimeout  = 10 * time.Second
	redacted     = "[REDACTED]"
)

var (
	// Forgejo tokens and runner secrets are 40 hexadecimal digits.
	secretPattern = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
	headerPattern = regexp.MustCompile(`(?i)(authorization:\s*(?:token|bearer|basic)\s+)\S+`)
)

type namedContainer struct {
	name      string
	container *testcontainers.DockerContainer
}

// Env is a Docker network with containers. It removes everything on Close.
type Env struct {
	network *testcontainers.DockerNetwork

	mu         sync.Mutex
	containers []namedContainer
	secrets    []string
	cleanups   []func(context.Context) error
}

// NewEnv makes a new network.
func NewEnv(ctx context.Context) (*Env, error) {
	nw, err := network.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("make the network: %w", err)
	}
	return &Env{network: nw}, nil
}

// Main runs the tests of one package with one Env. Call it from TestMain. If the
// setup or a test fails, it writes the container logs to TEST_LOG_DIR.
func Main(m *testing.M, setup func(context.Context, *Env) error) (code int) {
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	env, err := NewEnv(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "forgejotest:", err)
		return 1
	}
	code = 1
	defer func() {
		ctx := context.Background()
		if code != 0 {
			env.reportLogs(ctx)
		}
		if err := env.Close(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "forgejotest: clean up:", err)
			code = 1
		}
	}()

	if err := setup(ctx, env); err != nil {
		fmt.Fprintln(os.Stderr, "forgejotest: setup:", env.Redact(err.Error()))
		return code
	}
	code = m.Run()
	return code
}

func (e *Env) reportLogs(ctx context.Context) {
	dir := os.Getenv(logDirEnv)
	if dir == "" {
		var err error
		if dir, err = os.MkdirTemp("", "forgejotest-logs-"); err != nil {
			fmt.Fprintln(os.Stderr, "forgejotest:", err)
			return
		}
	}
	if err := e.DumpLogs(ctx, dir); err != nil {
		fmt.Fprintln(os.Stderr, "forgejotest: write logs:", err)
	}
	fmt.Fprintln(os.Stderr, "forgejotest: container logs are in", dir)
}

// Run starts a container in the network. The name is its DNS name in the network
// and the name of its log file.
func (e *Env) Run(
	ctx context.Context, name, image string, opts ...testcontainers.ContainerCustomizer,
) (*testcontainers.DockerContainer, error) {
	image, err := ensureImage(ctx, image)
	if err != nil {
		return nil, err
	}
	opts = append(opts, network.WithNetwork([]string{name}, e.network))
	c, err := testcontainers.Run(ctx, image, opts...)
	// A container that did not become ready still has logs and must go away.
	if c != nil {
		e.mu.Lock()
		e.containers = append(e.containers, namedContainer{name: name, container: c})
		e.mu.Unlock()
	}
	if err != nil {
		return nil, fmt.Errorf("start %s (%s): %w", name, image, err)
	}
	return c, nil
}

// AddCleanup registers work that Close does after it removes the containers.
func (e *Env) AddCleanup(cleanup func(context.Context) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cleanups = append(e.cleanups, cleanup)
}

// AddSecret registers a text that must not appear in logs.
func (e *Env) AddSecret(secret string) {
	if secret == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.secrets = append(e.secrets, secret)
}

// Redact removes all known secrets and all texts that look like a token.
func (e *Env) Redact(s string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, secret := range e.secrets {
		s = strings.ReplaceAll(s, secret, redacted)
	}
	s = headerPattern.ReplaceAllString(s, "${1}"+redacted)
	return secretPattern.ReplaceAllString(s, redacted)
}

func (e *Env) tracked() []namedContainer {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.containers)
}

// DumpLogs writes one file for each container, with no secrets.
func (e *Env) DumpLogs(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	var failures []error
	for _, c := range e.tracked() {
		logs, err := c.container.Logs(ctx)
		if err != nil {
			failures = append(failures, fmt.Errorf("logs of %s: %w", c.name, err))
			continue
		}
		content, err := io.ReadAll(logs)
		_ = logs.Close()
		if err != nil {
			failures = append(failures, fmt.Errorf("logs of %s: %w", c.name, err))
		}
		file := filepath.Join(dir, c.name+".log")
		if err := os.WriteFile(file, []byte(e.Redact(string(content))), 0o600); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Close removes the containers, then the network.
func (e *Env) Close(ctx context.Context) error {
	var failures []error
	containers := e.tracked()
	for _, c := range slices.Backward(containers) {
		if err := c.container.Terminate(ctx, testcontainers.StopTimeout(stopTimeout)); err != nil {
			failures = append(failures, fmt.Errorf("remove %s: %w", c.name, err))
		}
	}
	for _, cleanup := range e.cleanups {
		failures = append(failures, cleanup(ctx))
	}
	failures = append(failures, e.network.Remove(ctx))
	return errors.Join(failures...)
}

// randomHex gives 2*bytes hexadecimal digits.
func randomHex(bytes int) string {
	b := make([]byte, bytes)
	// Read from crypto/rand never returns an error.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
