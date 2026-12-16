// Command Mergen exposes resource types of OpenTofu-protocol providers as
// an HTTP API, without writing code per resource: it reads each type's
// schema from its provider, generates the OpenAPI contract from them, and
// serves create/read/update/delete through pkg/tofu. One configuration file
// per API says which, and how (see configFile).
//
//	mergen serve -config <api>.yaml
//	mergen gen   -config <api>.yaml [-o <api>-v1.json]
//	mergen version
//
// The service keeps no state: the caller keeps the id a create returns.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/infrapi/kut/pkg/auth"
	"github.com/infrapi/kut/pkg/config"
	"github.com/infrapi/kut/pkg/listener"
	"github.com/infrapi/kut/pkg/logger"
	"github.com/infrapi/kut/pkg/mcp"
	"github.com/infrapi/kut/pkg/server"
	"github.com/infrapi/kut/pkg/tofu"
)

const usage = `mergen serves resource types of Terraform providers as a REST API,
with the OpenAPI contract generated from their schemas.

Usage:
  mergen serve -config <api>.yaml
  mergen gen   -config <api>.yaml [-o <file>]
  mergen version

Commands:
  serve    serve the API of the configuration's providers
  gen      check the configuration against the providers' schemas, and write
           the contract the service would serve
  version  print the version

The configuration names the providers, each by source and version or by
binary_path, the resources to expose and the rules over them (see the
README). A provider named by source is installed from the network mirror of
Terraform's CLI configuration, TF_CLI_CONFIG_FILE. serve reads its settings
from the environment, INFRAPI_*.

Run 'mergen <command> -h' for its flags.
`

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errShown):
		os.Exit(2)
	case errors.As(err, new(usageError)):
		fmt.Fprintln(os.Stderr, "mergen:", err)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "mergen:", err)
		os.Exit(1)
	}
}

// usageError is a command line Mergen does not understand: exit 2.
type usageError string

func (e usageError) Error() string { return string(e) }

// errShown is a usage error whose message and usage were already written.
var errShown = errors.New("shown")

func run(args []string, stdout, stderr io.Writer) (err error) {
	if len(args) == 0 {
		if _, err := fmt.Fprint(stderr, usage); err != nil {
			return err
		}
		return errShown
	}
	cmd := args[0]
	switch cmd {
	case "-h", "-help", "--help", "help":
		_, err := fmt.Fprint(stdout, usage)
		return err
	case "version", "-version", "--version":
		_, err := fmt.Fprintln(stdout, "mergen", version())
		return err
	case "gen", "serve":
	default:
		return usageError(fmt.Sprintf("unknown command %q, run 'mergen -h' for the usage", cmd))
	}

	fs := flag.NewFlagSet("mergen "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "the API's configuration `file` (required)")
	out := new(string)
	if cmd == "gen" {
		out = fs.String("o", "-", "where to write the contract: a `file`, or - for stdout")
	}
	header := "Usage: mergen serve -config <api>.yaml\n\n" +
		"Serves the API of the configuration's providers; settings from INFRAPI_*.\n\n"
	if cmd == "gen" {
		header = "Usage: mergen gen -config <api>.yaml [-o <file>]\n\n" +
			"Checks the configuration as serve does at start, against the providers'\n" +
			"schemas, without their credentials, and writes the OpenAPI contract.\n\n"
	}
	// The flag package calls Usage without a way to fail: a failed write is
	// returned once Parse is done.
	var usageErr error
	fs.Usage = func() {
		if _, err := fmt.Fprint(fs.Output(), header); err != nil {
			usageErr = err
			return
		}
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); err != nil {
		switch {
		case usageErr != nil:
			return usageErr
		case errors.Is(err, flag.ErrHelp):
			return err
		}
		return errShown // the flag package wrote the error and the usage
	}
	switch {
	case fs.NArg() > 0:
		return usageError(fmt.Sprintf("%s: unexpected argument %q, run 'mergen %[1]s -h' for the usage", cmd, fs.Arg(0)))
	case *path == "":
		return usageError(fmt.Sprintf("%s: -config is required, run 'mergen %[1]s -h' for the usage", cmd))
	}
	f, err := readConfig(*path)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, name := range f.providerNames() {
		p := f.Providers[name]
		if p.Source == "" {
			continue
		}
		if p.BinaryPath, err = installProvider(ctx, p); err != nil {
			return fmt.Errorf("providers.%s: %w", name, err)
		}
		f.Providers[name] = p
	}

	a, contract, err := generate(ctx, f, *path)
	if err != nil {
		return err
	}
	if cmd == "gen" {
		if *out == "-" {
			_, err := stdout.Write(contract)
			return err
		}
		return os.WriteFile(*out, contract, 0o600) // #nosec G703 -- path given on the command line by the operator
	}
	return serve(ctx, f, a, contract)
}

// version is the module's version the binary was built from, as go build
// records it: the tag, or (devel).
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown)"
	}
	return info.Main.Version
}

// generate reads the schemas from the providers, each started for that
// alone, with no configuration nor credentials, and generates the contract.
func generate(ctx context.Context, f configFile, filename string) (a *api, contract []byte, err error) {
	sources := map[string]schemaSource{}
	for _, name := range f.providerNames() {
		p, err := tofu.Start(ctx, name, f.Providers[name].BinaryPath)
		if err != nil {
			return nil, nil, fmt.Errorf("providers.%s: %w", name, err)
		}
		defer func() { err = errors.Join(err, p.Close()) }()
		sources[name] = p
	}
	return build(f, filename, sources)
}

// build reads the schemas from the providers and generates the contract,
// which kin-openapi (through the server) will load and validate.
func build(f configFile, filename string, sources map[string]schemaSource) (*api, []byte, error) {
	schemas, err := loadSchemas(sources, f.served)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", filename, err)
	}
	a := &api{
		name: f.apiName(), providers: f.providerNames(), basePath: f.API.BasePath, namespacePattern: f.API.NamespacePattern,
		served: f.served, dataServed: f.dataServed, types: schemas, bearer: f.Auth != nil,
	}
	if a.rules, a.errors, err = parseRules(f, filename, schemas); err != nil {
		return nil, nil, err
	}
	if a.dataSources, err = loadDataSchemas(sources, f.dataServed); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", filename, err)
	}
	if a.dataRules, err = parseDataRules(f, filename, a.dataSources); err != nil {
		return nil, nil, err
	}
	contract, err := json.MarshalIndent(a.document(), "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("encode contract: %w", err)
	}
	return a, append(contract, '\n'), nil
}

func serve(ctx context.Context, f configFile, a *api, contract []byte) (err error) {
	vars, err := config.NewConfig()
	if err != nil {
		return err
	}
	cfg, err := vars.GetAppConfig()
	if err != nil {
		return err
	}
	log, err := logger.New(logger.Options{Level: cfg.AppLogLevel.String(), Format: cfg.AppLogFormat})
	if err != nil {
		return err
	}
	logger.SetDefault(log)

	sp, err := startProviders(ctx, f)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sp.close()) }()

	// The bridged MCP servers' tools are routes of the API: in the
	// contract it serves and enforces, and Kayra reads.
	bs, err := startBridges(ctx, f, sp.configs, os.LookupEnv)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, bs.close()) }()
	if contract, err = bs.contract(contract); err != nil {
		return err
	}

	opts := []server.Option{server.WithOpenAPI(server.OpenAPISpec{
		Name: f.apiName() + " v1", Path: f.apiName() + "/v1.json", Content: contract,
	})}
	if len(sp.pools) > 0 {
		opts = append(opts, server.WithOperations(providersOperation))
	}
	var rbac *access
	if f.Auth != nil {
		// PublicURL makes the API a resource for OAuth clients: a token of
		// Kayra's authorization server must be for it, and a 401 names its
		// metadata (WithProtectedResource), which names Kayra
		client, err := auth.NewClient(auth.ClientOptions{BaseURL: f.Auth.URL, CacheTTL: f.Auth.CacheTTL, PublicURL: cfg.AppUrl})
		if err != nil {
			return err
		}
		// Every route added after the engine's own <root>/-/ endpoints needs a
		// token the service resolves.
		opts = append(opts, server.WithAuth(client.Middleware()), server.WithProtectedResource(client.AuthorizationServer))
		if *f.Auth.Authorize {
			rbac = &access{checker: client, api: f.Auth.API}
		}
	}
	root := f.API.Root()
	engine, err := server.NewServerGin(cfg, []string{root}, opts...)
	if err != nil {
		return err
	}
	h := newHandlers(a, sp.sets)
	h.access = rbac
	h.routes(engine)
	if err := bs.routes(engine, h); err != nil {
		return err
	}
	if len(sp.pools) > 0 {
		providersRoute(engine.Group(root), sp.pools, f.Namespaces.MaxProviders)
	}
	var mh *mcp.Handler
	if f.MCP.enabled() {
		// Tools call the routes above in process, with the caller's token.
		opts, err := mcpOptions(f, a, bs)
		if err != nil {
			return err
		}
		if mh, err = mcp.New(contract, engine, opts); err != nil {
			return err
		}
		engine.Any(root+server.MCPPath, gin.WrapH(mh))
	}

	socket, err := listener.Listen(cfg)
	if err != nil {
		return err
	}
	open := newOpenConns(engine)
	srv := &http.Server{Handler: open, ReadHeaderTimeout: 10 * time.Second, ConnState: open.track}
	if mh != nil {
		// The MCP clients' requests held open to be notified last until they
		// leave: ended as the shutdown starts.
		srv.RegisterOnShutdown(mh.Close)
	}
	served := make(chan error, 1)
	go func() {
		log.Info("listening", logger.String("addr", socket.Addr().String()))
		served <- srv.Serve(socket)
	}()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log.Info("stopping", logger.Int("connections", open.count()))
	if err := srv.Shutdown(shutdown); err != nil {
		// What held the shutdown: the connections still active, and the
		// requests they were serving.
		for _, c := range open.active() {
			log.Warn("still active at shutdown", logger.String("remote", c.remote), logger.String("request", c.request), logger.String("since", c.since))
		}
		return errors.Join(fmt.Errorf("shutdown: %w", err), srv.Close())
	}
	return nil
}

// configure configures p with config, the keys only its bridges read left out.
func configure(ctx context.Context, p *tofu.Provider, config map[string]any, bridgeKeys map[string]bool) error {
	schema, err := p.ConfigSchema()
	if err != nil {
		return err
	}
	return p.Configure(ctx, "", providerOnly(config, schema, bridgeKeys))
}

// startedProviders are the API's providers once started: each one's
// processes and timeout for the handlers, its configuration for the bridges,
// and its pool, with namespaces.
type startedProviders struct {
	sets    map[string]providerSet
	configs map[string]*namespaceConfigs
	pools   []*pool
	closers []func() error
}

func (sp *startedProviders) close() error {
	var errs []error
	for _, c := range sp.closers {
		errs = append(errs, c())
	}
	return errors.Join(errs...)
}

// startProviders starts each provider: one process that serves every
// namespace, or, with namespaces configured, a pool that starts one per
// namespace on demand, its secret read from Vault, which one AppRole logs
// in to for all.
func startProviders(ctx context.Context, f configFile) (_ *startedProviders, err error) {
	// sp, not the result: a failure returns nil, and stops what started.
	sp := &startedProviders{sets: map[string]providerSet{}, configs: map[string]*namespaceConfigs{}}
	defer func() {
		if err != nil {
			err = errors.Join(err, sp.close())
		}
	}()
	var vc vaultConfig
	var v *namespaceSecrets
	if f.Namespaces != nil {
		if vc, err = f.Namespaces.Vault.resolved(os.LookupEnv); err != nil {
			return nil, err
		}
		if v, err = newNamespaceSecrets(ctx, vc, 0); err != nil {
			return nil, err
		}
	}
	for _, name := range f.providerNames() {
		pc := f.Providers[name]
		base, err := pc.resolved(os.LookupEnv)
		if err != nil {
			return nil, fmt.Errorf("providers.%s.%w", name, err)
		}
		configs := &namespaceConfigs{base: base, ttl: bridgeCredentialTTL, now: time.Now}
		sp.configs[name] = configs
		bridgeKeys := f.bridgeKeys(name)
		if f.Namespaces == nil {
			p, err := tofu.Start(ctx, name, pc.BinaryPath)
			if err != nil {
				return nil, fmt.Errorf("providers.%s: %w", name, err)
			}
			sp.closers = append(sp.closers, p.Close)
			if err := configure(ctx, p, base, bridgeKeys); err != nil {
				return nil, fmt.Errorf("providers.%s: %w", name, err)
			}
			sp.sets[name] = providerSet{providers: newShared(p, pc.Parallelism), timeout: pc.Timeout}
			continue
		}

		mount, path := vc.secretPlace(name, pc)
		if pc.Vault != nil {
			x, err := expand(path, os.LookupEnv)
			if err != nil {
				return nil, fmt.Errorf("providers.%s.vault.path: %w", name, err)
			}
			path, _ = x.(string) // expand turns a string into a string
		}
		secrets := v.at(mount, path)
		configs.secret = secrets.namespaceConfig
		pl := newPool(name, func(ctx context.Context, namespace string) (process, error) {
			secret, err := secrets.namespaceConfig(ctx, namespace)
			if err != nil {
				return nil, err
			}
			p, err := tofu.Start(ctx, name, pc.BinaryPath)
			if err != nil {
				return nil, err
			}
			config := maps.Clone(base)
			maps.Copy(config, secret)
			if err := configure(ctx, p, config, bridgeKeys); err != nil {
				return nil, errors.Join(err, p.Close())
			}
			return p, nil
		}, *f.Namespaces, pc.Parallelism)
		go pl.sweepEvery(ctx, min(f.Namespaces.Idle, f.Namespaces.MaxAge)/4)
		sp.closers = append(sp.closers, pl.Close)
		sp.pools = append(sp.pools, pl)
		sp.sets[name] = providerSet{providers: pl, timeout: pc.Timeout}
	}
	return sp, nil
}
