package forgejotest

import (
	"context"
	"fmt"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	runnerImage = "code.forgejo.org/forgejo/runner:12"
	// RunnerLabel is the value for "runs-on" in a workflow of a test.
	RunnerLabel = "docker"
)

// runnerScript registers the runner one time, then runs it. Jobs run on the
// "host", which is the runner container itself.
const runnerScript = `cd /tmp &&
if [ ! -f .runner ]; then
  forgejo-runner create-runner-file --instance %[1]s --secret %[2]s --name %[3]s &&
  sed -i 's/"labels": *null/"labels":["docker:host"]/' .runner &&
  printf 'runner:\n  labels: ["docker:host"]\n' > config.yml
fi &&
exec forgejo-runner daemon -c config.yml`

// Runner is a real Forgejo Runner in a container.
type Runner struct {
	// Name is the runner name in Forgejo.
	Name      string
	container *testcontainers.DockerContainer
}

// RegisterRunner registers a runner and does not start it, so it is offline.
// The scope is empty for the full instance, or "owner" or "owner/repo".
func (f *Forgejo) RegisterRunner(ctx context.Context, name, scope string) error {
	_, err := f.registerRunner(ctx, name, scope)
	return err
}

func (f *Forgejo) registerRunner(ctx context.Context, name, scope string) (secret string, err error) {
	secret = randomHex(20)
	f.env.AddSecret(secret)
	args := []string{
		"forgejo-cli", "actions", "register",
		"--secret", secret, "--name", name, "--labels", RunnerLabel + ":host",
	}
	if scope != "" {
		args = append(args, "--scope", scope)
	}
	if _, err := f.cli(ctx, args...); err != nil {
		return "", fmt.Errorf("register the runner: %w", err)
	}
	return secret, nil
}

// StartRunner registers a runner for the full instance and starts it.
func (f *Forgejo) StartRunner(ctx context.Context, name string) (*Runner, error) {
	secret, err := f.registerRunner(ctx, name, "")
	if err != nil {
		return nil, err
	}

	c, err := f.env.Run(ctx, name, runnerImage,
		testcontainers.WithEntrypoint("sh", "-c"),
		testcontainers.WithCmd(fmt.Sprintf(runnerScript, f.InternalURL(), secret, name)),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute,
			wait.ForLog("declared successfully").WithPollInterval(PollInterval)),
	)
	if err != nil {
		return nil, err
	}
	return &Runner{Name: name, container: c}, nil
}

// Stop stops the runner. Forgejo shows it as offline after about one minute.
func (r *Runner) Stop(ctx context.Context) error {
	timeout := stopTimeout
	return r.container.Stop(ctx, &timeout)
}

// Start starts a stopped runner again.
func (r *Runner) Start(ctx context.Context) error {
	return r.container.Start(ctx)
}
