package forgejotest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	// AdminUser is the site administrator that the helper creates.
	AdminUser = "root1"

	forgejoAlias = "forgejo"
	forgejoPort  = "3000/tcp"
	startTimeout = 3 * time.Minute
)

var tokenPattern = regexp.MustCompile(`(?m)^[0-9a-f]{40}\s*$`)

// ForgejoOptions configures one Forgejo container.
type ForgejoOptions struct {
	// Version is the Forgejo version. The zero value means SelectedVersion.
	Version Version
	// Env adds or replaces environment variables of the container, for example
	// FORGEJO__api__MAX_RESPONSE_ITEMS.
	Env map[string]string
	// Alias is the DNS name in the network. The default is "forgejo".
	Alias string
}

// Forgejo is a running Forgejo instance with an administrator.
type Forgejo struct {
	Version Version

	env       *Env
	container *testcontainers.DockerContainer
	alias     string
	// setupToken has all scopes. Only the helper uses it.
	setupToken string
}

// StartForgejo starts Forgejo with SQLite and quota on, and creates AdminUser.
func (e *Env) StartForgejo(ctx context.Context, o ForgejoOptions) (*Forgejo, error) {
	if o.Version == (Version{}) {
		v, err := SelectedVersion()
		if err != nil {
			return nil, err
		}
		o.Version = v
	}
	if o.Alias == "" {
		o.Alias = forgejoAlias
	}
	f := &Forgejo{Version: o.Version, env: e, alias: o.Alias}

	env := map[string]string{
		"FORGEJO__security__INSTALL_LOCK": "true",
		"FORGEJO__database__DB_TYPE":      "sqlite3",
		"FORGEJO__quota__ENABLED":         "true",
		"FORGEJO__server__ROOT_URL":       f.InternalURL() + "/",
	}
	maps.Copy(env, o.Env)

	c, err := e.Run(ctx, o.Alias, o.Version.Image,
		testcontainers.WithEnv(env),
		testcontainers.WithExposedPorts(forgejoPort),
		testcontainers.WithWaitStrategyAndDeadline(startTimeout,
			wait.ForHTTP("/api/healthz").WithPort(forgejoPort).WithPollInterval(PollInterval)),
	)
	if err != nil {
		return nil, err
	}
	f.container = c

	password := "Pw1!-" + randomHex(16)
	e.AddSecret(password)
	if _, err := f.cli(ctx, "admin", "user", "create", "--admin", "--username", AdminUser,
		"--password", password, "--email", AdminUser+"@example.test", "--must-change-password=false"); err != nil {
		return nil, fmt.Errorf("create the administrator: %w", err)
	}
	if f.setupToken, err = f.CreateToken(ctx, "all"); err != nil {
		return nil, err
	}
	return f, nil
}

// InternalURL is the address of Forgejo for containers in the same network.
func (f *Forgejo) InternalURL() string {
	return "http://" + f.alias + ":3000"
}

// URL is the address of Forgejo for the test process. It changes when Forgejo
// starts again, because Docker gives a new random port.
func (f *Forgejo) URL(ctx context.Context) (string, error) {
	return f.container.PortEndpoint(ctx, forgejoPort, "http")
}

// cli runs the forgejo command in the container.
func (f *Forgejo) cli(ctx context.Context, args ...string) (string, error) {
	code, reader, err := f.container.Exec(ctx, append([]string{"forgejo"}, args...),
		tcexec.WithUser("git"), tcexec.Multiplexed())
	if err != nil {
		return "", err
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("forgejo %s: exit code %d: %s", args[0], code, f.env.Redact(string(output)))
	}
	return string(output), nil
}

// CreateToken makes an API token of the administrator with the scopes, for
// example "read:admin".
func (f *Forgejo) CreateToken(ctx context.Context, scopes ...string) (string, error) {
	output, err := f.cli(ctx, "admin", "user", "generate-access-token", "--username", AdminUser,
		"--token-name", "test-"+randomHex(8), "--scopes", strings.Join(scopes, ","), "--raw")
	if err != nil {
		return "", fmt.Errorf("create a token: %w", err)
	}
	token := strings.TrimSpace(tokenPattern.FindString(output))
	if token == "" {
		return "", errors.New("create a token: no token in the output of forgejo")
	}
	f.env.AddSecret(token)
	return token, nil
}

// API sends a request with all rights of the administrator. The path starts with
// a slash, for example /api/v1/version. It decodes the reply into out if out is
// not nil.
func (f *Forgejo) API(ctx context.Context, method, path string, body, out any) error {
	base, err := f.URL(ctx)
	if err != nil {
		return err
	}
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, content)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+f.setupToken)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, f.env.Redact(string(reply)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(reply, out)
}

// CreateRepo makes a private repository of AdminUser with a first commit on the
// branch main.
func (f *Forgejo) CreateRepo(ctx context.Context, name string) error {
	return f.API(ctx, http.MethodPost, "/api/v1/user/repos", map[string]any{
		"name": name, "private": true, "auto_init": true, "default_branch": "main",
	}, nil)
}

// CreateOrg makes an organization.
func (f *Forgejo) CreateOrg(ctx context.Context, name string) error {
	return f.API(ctx, http.MethodPost, "/api/v1/orgs", map[string]any{"username": name}, nil)
}

// CreateWorkflow commits the file .forgejo/workflows/<file> to the branch main.
func (f *Forgejo) CreateWorkflow(ctx context.Context, owner, repo, file, content string) error {
	path := fmt.Sprintf("/api/v1/repos/%s/%s/contents/.forgejo/workflows/%s",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(file))
	return f.API(ctx, http.MethodPost, path, map[string]any{
		"content": base64.StdEncoding.EncodeToString([]byte(content)),
		"message": file,
		"branch":  "main",
	}, nil)
}

// Stop stops the container. Its data stays.
func (f *Forgejo) Stop(ctx context.Context) error {
	timeout := stopTimeout
	return f.container.Stop(ctx, &timeout)
}

// Start starts a stopped container again and waits until Forgejo is healthy.
func (f *Forgejo) Start(ctx context.Context) error {
	if err := f.container.Start(ctx); err != nil {
		return err
	}
	return Eventually(ctx, startTimeout, func(ctx context.Context) error {
		return f.API(ctx, http.MethodGet, "/api/v1/version", nil, nil)
	})
}
