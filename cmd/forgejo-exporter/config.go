package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/prometheus/common/promslog"
	promslogflag "github.com/prometheus/common/promslog/flag"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"
	"github.com/prometheus/exporter-toolkit/web/kingpinflag"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	programName = "forgejo-exporter"
	// tokenEnv is not the variable of a flag, because there is no token flag.
	tokenEnv             = "FORGEJO_EXPORTER_TOKEN"
	defaultListenAddress = ":10070"
)

type config struct {
	forgejoURL string
	tokenFile  string
	token      string

	// collectors tells for each name in optionalCollectors if it is on.
	collectors map[string]*bool

	repositoriesInterval time.Duration
	actionsInterval      time.Duration
	include              *regexp.Regexp
	exclude              *regexp.Regexp
	concurrency          int

	web *web.FlagConfig
	log promslog.Config
}

// parseConfig reads the flags and the environment variables. kingpin derives
// each variable from the flag name, for example FORGEJO_EXPORTER_FORGEJO_URL.
func parseConfig(args []string, output io.Writer) (*config, error) {
	cfg := &config{collectors: map[string]*bool{}, log: promslog.Config{Writer: output}}

	app := kingpin.New(programName, "Prometheus exporter for Forgejo. "+
		"Each flag of the configuration has an environment variable. The token comes from --forgejo.token-file or from "+tokenEnv+".").
		DefaultEnvars()
	app.UsageWriter(output)
	app.ErrorWriter(output)
	app.Version(version.Print(programName))
	app.HelpFlag.Short('h')
	// A deployment can use FORGEJO_EXPORTER_VERSION for its own purpose. With a
	// variable for this flag, a value such as "1.2.3" stops the program.
	app.HelpFlag.NoEnvar()
	app.VersionFlag.NoEnvar()

	app.Flag("forgejo.url", "Base URL of Forgejo. It can contain a sub-path.").
		Required().StringVar(&cfg.forgejoURL)
	app.Flag("forgejo.token-file", "File that contains the API token.").
		StringVar(&cfg.tokenFile)
	app.Flag("forgejo.concurrency", "Maximum number of parallel requests to Forgejo.").
		Default("4").IntVar(&cfg.concurrency)

	for _, c := range optionalCollectors {
		cfg.collectors[c.name] = app.Flag("collector."+c.name, "Collect "+c.data+".").
			Default(strconv.FormatBool(c.onByDefault)).Bool()
	}

	app.Flag("repositories.interval", "Time between two full passes over all repositories.").
		Default("5m").DurationVar(&cfg.repositoriesInterval)
	app.Flag("actions.interval", "Time between two checks of the active repositories.").
		Default("1m").DurationVar(&cfg.actionsInterval)
	include := app.Flag("repositories.include",
		"Regular expression. Only repositories whose full owner/name matches it get metrics.").String()
	exclude := app.Flag("repositories.exclude",
		"Regular expression. Repositories whose full owner/name matches it get no metrics.").String()

	cfg.web = kingpinflag.AddFlags(app, defaultListenAddress)
	promslogflag.AddFlags(app, &cfg.log)

	if _, err := app.Parse(args); err != nil {
		return nil, err //nolint:wrapcheck // The message of kingpin is complete.
	}
	return cfg, cfg.complete(*include, *exclude)
}

// complete checks the values and reads the token.
func (cfg *config) complete(include, exclude string) error {
	if _, err := forgejo.ParseBaseURL(cfg.forgejoURL); err != nil {
		return fmt.Errorf("--forgejo.url: %w", err)
	}
	if cfg.concurrency < 1 {
		return errors.New("--forgejo.concurrency must be 1 or more")
	}
	if cfg.repositoriesInterval <= 0 {
		return errors.New("--repositories.interval must be more than 0")
	}
	if cfg.actionsInterval <= 0 {
		return errors.New("--actions.interval must be more than 0")
	}

	var err error
	if cfg.include, err = fullMatch("--repositories.include", include); err != nil {
		return err
	}
	if cfg.exclude, err = fullMatch("--repositories.exclude", exclude); err != nil {
		return err
	}

	cfg.token, err = loadToken(cfg.tokenFile)
	return err
}

// fullMatch compiles an expression that must match the full text. An empty
// expression gives nil.
func fullMatch(flag, expr string) (*regexp.Regexp, error) {
	if expr == "" {
		return nil, nil //nolint:nilnil // nil means "no filter".
	}
	// Compile the input alone first, so that the error shows the input.
	if _, err := regexp.Compile(expr); err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	re, err := regexp.Compile("^(?:" + expr + ")$")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	return re, nil
}

// tokenReloader reads the token file again. It is nil if the token is from the
// environment, which cannot change.
func (cfg *config) tokenReloader() func() (string, error) {
	file := cfg.tokenFile
	if file == "" {
		return nil
	}
	return func() (string, error) { return loadToken(file) }
}

func loadToken(file string) (string, error) {
	token := os.Getenv(tokenEnv)
	switch {
	case file != "" && token != "":
		return "", errors.New("set only one of --forgejo.token-file and " + tokenEnv)
	case file != "":
		content, err := os.ReadFile(file) //nolint:gosec // The user names the file.
		if err != nil {
			return "", fmt.Errorf("read the token file: %w", err)
		}
		token = string(content)
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("no token; set --forgejo.token-file or " + tokenEnv)
	}
	// Do not put the token in the message.
	if strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("the token must not contain spaces or line breaks")
	}
	return token, nil
}
