package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// A configuration file is everything an API needs: its providers, which
// binary each runs and how to configure it, the resources to expose, each a
// type of one of them, the rules laid over their schemas, and which HTTP
// error a provider's failure stands for.
//
//	api:
//	  base_path: /{provider}/v1/namespaces/{namespace}   # as by default, with one provider
//	  namespace_pattern: '^[a-z0-9][a-z0-9_-]{0,62}$'    # as by default
//	providers:
//	  example:                                # its types' prefix: example_project is its
//	    binary_path: providers/.../terraform-provider-example_v1.2.0
//	    config:
//	      url: https://example.com
//	      token: ${EXAMPLE_TOKEN}             # from the environment
//	resources:
//	  projects:                               # the resource's name in the API
//	    type: example_project
//	    attributes:
//	      owner:
//	        value: ns                         # set by the service, not the caller
//	        hidden: true                      # nor shown to the caller
//	      slug:
//	        default: spec.name.replace(" ", "-")
//	        pattern: '^[a-zA-Z0-9_-]{1,40}$'
//	  example_group: {}                       # a type as the key: /group
//	errors:
//	  - code: already_exists
//	    match: '\(status 409\)'
//	    status: 409
//
// Expressions are CEL (https://cel.dev) with its strings and regex
// extensions; they see the request body as spec and the namespace of the path
// as ns, CEL reserving the word namespace.
type configFile struct {
	API apiConfig `yaml:"api"`
	// Providers are the API's providers, by name: a resource's provider is
	// its provider:, or the one named as its type's prefix.
	Providers   map[string]providerConfig `yaml:"providers"`
	Namespaces  *namespacesConfig         `yaml:"namespaces"`
	Auth        *authConfig               `yaml:"auth"`
	Types       map[string]typeRules      `yaml:"resources"`
	DataSources map[string]typeRules      `yaml:"data_sources"`
	Errors      []errorRuleSpec           `yaml:"errors"`
	MCP         *mcpConfig                `yaml:"mcp"`

	// served are the resources and the data sources, by name, as
	// parseConfig resolved them: type, provider, path segment.
	served, dataServed map[string]served
}

// served is a resource or a data source of the API: its Terraform type, the
// provider entry that serves it, and its path segment, the resource the RBAC
// grants.
type served struct {
	typ, provider, segment string
}

const (
	defaultBasePath = "/{provider}/v1/namespaces/{namespace}"
	// defaultNamespacePattern is lower case letters, digits, - and _, 63 at
	// most: the namespace may end up in a Vault path or mount, or, through a
	// rule's ns, in an attribute with a format of its own.
	defaultNamespacePattern = `^[a-z0-9][a-z0-9_-]{0,62}$`
)

type apiConfig struct {
	// BasePath is what the API's paths start with, before the resource:
	// /{provider}/v1/namespaces/{namespace} unless set, with one provider.
	// {provider} is the provider's name, with one provider only; {namespace},
	// a whole segment, is required: it picks
	// the provider's credentials. What comes before {namespace}, without a
	// final /namespaces, is the API's root (Root): /{provider}/v1, the
	// operational endpoints going under <root>/-/.
	BasePath string `yaml:"base_path"`
	// NamespacePattern is the regular expression a namespace matches, in the
	// contract and so for every request: defaultNamespacePattern unless set. It is
	// searched in the namespace, as OpenAPI does: anchor it.
	NamespacePattern string `yaml:"namespace_pattern"`
}

type providerConfig struct {
	// BinaryPath is the provider's plugin binary; or Source and Version.
	BinaryPath string `yaml:"binary_path"`
	// Source, [host/]namespace/type, and Version name a provider installed
	// as terraform init installs it, from Terraform's CLI configuration:
	// from its plugin_cache_dir, or its network_mirror into it.
	Source  string `yaml:"source"`
	Version string `yaml:"version"`
	// Parallelism is how many requests the provider gets at once; the others
	// wait. 10 unless set, as Terraform's -parallelism.
	Parallelism int `yaml:"parallelism"`
	// Timeout bounds a create, update or delete, which goes on when the
	// caller leaves: 10m unless set.
	Timeout time.Duration `yaml:"timeout"`
	// Config is the provider's configuration block. ${VAR} in its strings is
	// the environment variable VAR, which must be set; $$ is a $.
	Config map[string]any `yaml:"config"`
	// Errors are this provider's error rules, tried before the top-level
	// ones.
	Errors []errorRuleSpec `yaml:"errors"`
	// Vault is where this provider's secret is, over namespaces.vault's:
	// a path without {namespace} is one secret every namespace shares.
	Vault *providerVault `yaml:"vault"`
}

// providerVault is a provider's own place in Vault, under namespaces.vault.
type providerVault struct {
	Mount string `yaml:"mount"`
	Path  string `yaml:"path"`
}

// namespacesConfig gives each namespace a process of each provider, configured
// with the namespace's secret in Vault for that provider laid over its
// config. Without it, one process of each provider serves every namespace.
type namespacesConfig struct {
	// Idle stops a namespace's process unused for that long: 10m unless set.
	Idle time.Duration `yaml:"idle"`
	// MaxAge stops a process that old once no request holds it, so that
	// rotated credentials are read again: 1h unless set.
	MaxAge time.Duration `yaml:"max_age"`
	// MaxProviders bounds the processes of a provider running at once: 20
	// unless set.
	MaxProviders int         `yaml:"max_providers"`
	Vault        vaultConfig `yaml:"vault"`
}

// vaultConfig is where the namespaces' secrets are, and the AppRole to read
// them with. ${VAR} in its values is the environment variable VAR.
type vaultConfig struct {
	Address string `yaml:"address"`
	// CACert is a file of the CA that signed Vault's certificate, when the
	// system's do not.
	CACert string `yaml:"ca_cert"`
	// AppRoleMount is where the AppRole auth method is mounted: approle
	// unless set.
	AppRoleMount string `yaml:"approle_mount"`
	RoleID       string `yaml:"role_id"`
	// SecretID, or SecretIDFile, a file holding it, read at each login.
	SecretID     string `yaml:"secret_id"`
	SecretIDFile string `yaml:"secret_id_file"`
	// Mount is where the KV v2 engine is mounted, {namespace} and {provider}
	// replaced, for an engine per namespace: secret unless set.
	Mount string `yaml:"mount"`
	// Path is the namespace's secret under Mount, {namespace} and {provider}
	// (the provider's name) replaced. Mount or Path must have {namespace}: a
	// secret all namespaces share would give them the same credentials, which
	// only a provider's own vault.path may. With several providers, they must
	// have {provider} too.
	Path string `yaml:"path"`
}

type typeRules struct {
	// Type is the Terraform type: the key itself unless set.
	Type string `yaml:"type"`
	// Provider is the providers entry that serves it: the one named as
	// its type's prefix unless set.
	Provider   string                   `yaml:"provider"`
	Attributes map[string]attributeRule `yaml:"attributes"`
	// MCP is the entry's own MCP setting: false, no tool; {writes: b}, a
	// resource's create, update and delete tools over mcp.writes.
	MCP *mcpRule `yaml:"mcp"`
}

// mcpRule is a resource's or a data source's MCP setting.
type mcpRule struct {
	// Off: the entry has no tool, nor a document; it stays in the REST API.
	Off bool
	// Writes, when set, is the resource's mcp.writes.
	Writes *bool
}

// UnmarshalYAML reads mcp: false, or mcp: {writes: true|false}.
func (r *mcpRule) UnmarshalYAML(n *yaml.Node) error {
	const want = "want false, or {writes: true|false}"
	switch n.Kind {
	case yaml.ScalarNode:
		var on bool
		if err := n.Decode(&on); err != nil {
			return fmt.Errorf("mcp: %s", want)
		}
		if on {
			return fmt.Errorf("mcp: true is the default: %s", want)
		}
		r.Off = true
		return nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			if key.Value != "writes" {
				return fmt.Errorf("mcp: unknown key %q: %s", key.Value, want)
			}
			var w bool
			if err := val.Decode(&w); err != nil {
				return fmt.Errorf("mcp.writes: want true or false")
			}
			r.Writes = &w
		}
		return nil
	default:
		return fmt.Errorf("mcp: %s", want)
	}
}

// off tells whether the entry has no MCP tool.
func (t typeRules) mcpOff() bool { return t.MCP != nil && t.MCP.Off }

type attributeRule struct {
	Value       *string  `yaml:"value"`
	Default     *string  `yaml:"default"`
	Hidden      bool     `yaml:"hidden"`
	IgnoreDrift bool     `yaml:"ignore_drift"`
	Pattern     string   `yaml:"pattern"`
	MinLength   *int     `yaml:"minLength"`
	MaxLength   *int     `yaml:"maxLength"`
	Enum        []string `yaml:"enum"`
	Description string   `yaml:"description"`
}

type errorRuleSpec struct {
	Code      string `yaml:"code"`
	Match     string `yaml:"match"`
	Status    int    `yaml:"status"`
	Title     string `yaml:"title"`
	Retryable bool   `yaml:"retryable"`
}

func readConfig(path string) (configFile, error) {
	src, err := os.ReadFile(path) // #nosec G304 G703 -- path given on the command line by the operator
	if err != nil {
		return configFile{}, fmt.Errorf("read config: %w", err)
	}
	return parseConfig(src, path)
}

func parseConfig(src []byte, filename string) (configFile, error) {
	var f configFile
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		switch {
		case strings.Contains(err.Error(), "field types not found"):
			return configFile{}, fmt.Errorf("%s: types: renamed resources: %w", filename, err)
		case strings.Contains(err.Error(), "field provider not found"):
			return configFile{}, fmt.Errorf("%s: provider: now providers, the providers by name, each its types' prefix (grafana: for grafana_folder): %w", filename, err)
		}
		return configFile{}, fmt.Errorf("%s: %w", filename, err)
	}
	if len(f.Providers) == 0 {
		return configFile{}, fmt.Errorf("%s: providers: name at least one provider, by its types' prefix", filename)
	}
	for _, name := range f.providerNames() {
		p, err := checkProvider(name, f.Providers[name], f.Namespaces != nil)
		if err != nil {
			return configFile{}, fmt.Errorf("%s: providers.%s: %w", filename, name, err)
		}
		f.Providers[name] = p
	}
	if err := f.API.check(f.providerNames()); err != nil {
		return configFile{}, fmt.Errorf("%s: api.base_path: %w", filename, err)
	}
	if err := f.API.checkNamespacePattern(); err != nil {
		return configFile{}, fmt.Errorf("%s: api.namespace_pattern: %w", filename, err)
	}
	if len(f.Types) == 0 && len(f.DataSources) == 0 {
		return configFile{}, fmt.Errorf("%s: resources, data_sources: name at least one resource or data source to expose", filename)
	}
	var err error
	if f.served, err = f.resolve("resources", f.Types); err != nil {
		return configFile{}, fmt.Errorf("%s: %w", filename, err)
	}
	if f.dataServed, err = f.resolve("data_sources", f.DataSources); err != nil {
		return configFile{}, fmt.Errorf("%s: %w", filename, err)
	}
	for _, name := range sortedKeys(f.DataSources) {
		if r := f.DataSources[name].MCP; r != nil && r.Writes != nil {
			return configFile{}, fmt.Errorf("%s: data_sources.%s.mcp.writes: a data source is read only: mcp: false, or nothing", filename, name)
		}
	}
	if f.Auth != nil {
		if err := f.Auth.check(f.API.BasePath); err != nil {
			return configFile{}, fmt.Errorf("%s: auth: %w", filename, err)
		}
	}
	if f.MCP != nil {
		if err := f.MCP.load(filepath.Dir(filename)); err != nil {
			return configFile{}, fmt.Errorf("%s: mcp: %w", filename, err)
		}
		if err := f.checkBridges(); err != nil {
			return configFile{}, fmt.Errorf("%s: mcp.%w", filename, err)
		}
	}
	if f.Namespaces != nil {
		if err := f.Namespaces.check(f.Providers); err != nil {
			return configFile{}, fmt.Errorf("%s: namespaces: %w", filename, err)
		}
	}
	return f, nil
}

// providerEntry is a providers entry's name: lower case letters, digits, _
// and -, as a type's prefix is; it goes in Vault paths and in metrics.
var providerEntry = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// resourceName is a resource's or a data source's name in the API, a path
// segment: lower case letters, digits, _ and -.
var resourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// checkProvider sets a provider's defaults and refuses what would not start.
func checkProvider(name string, p providerConfig, namespaced bool) (providerConfig, error) {
	if !providerEntry.MatchString(name) {
		return p, fmt.Errorf("want a name of lower case letters, digits, _ and -, its types' prefix")
	}
	switch {
	case p.BinaryPath == "" && p.Source == "":
		return p, errors.New("binary_path, or source and version, is required")
	case p.BinaryPath != "" && (p.Source != "" || p.Version != ""):
		return p, errors.New("binary_path, or source and version, not both")
	case p.Source != "":
		if _, err := parseSource(p.Source); err != nil {
			return p, err
		}
		if !providerVersion.MatchString(p.Version) {
			return p, fmt.Errorf("version %q: want an exact version, such as 1.2.0", p.Version)
		}
	}
	if p.Parallelism == 0 {
		p.Parallelism = 10
	}
	if p.Timeout == 0 {
		p.Timeout = 10 * time.Minute
	}
	if p.Parallelism < 0 || p.Timeout < 0 {
		return p, errors.New("parallelism and timeout must be positive")
	}
	if p.Vault != nil && !namespaced {
		return p, errors.New("vault: a provider's own secret needs namespaces.vault, to log in")
	}
	if p.Vault != nil && p.Vault.Path == "" {
		return p, errors.New("vault: path is required")
	}
	for i, es := range p.Errors {
		if _, err := compileErrorRule(es); err != nil {
			return p, fmt.Errorf("errors[%d] (%s): %w", i, es.Code, err)
		}
	}
	return p, nil
}

// resolve resolves the resources or the data sources, of section: each one's
// type, provider and path segment, refusing a name twice.
func (f configFile) resolve(section string, entries map[string]typeRules) (map[string]served, error) {
	out := make(map[string]served, len(entries))
	segments := map[string]string{}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := entries[name]
		s := served{typ: r.Type, provider: r.Provider, segment: name}
		if s.typ == "" {
			// the key is a type: its segment is the type without its prefix
			s.typ = name
			prefix, rest, ok := strings.Cut(name, "_")
			if !ok || rest == "" {
				return nil, fmt.Errorf("%s.%s: no type: give it one, or name it as a type, prefix_name", section, name)
			}
			s.segment = rest
			if s.provider == "" {
				s.provider = prefix
			}
		} else if !resourceName.MatchString(name) {
			return nil, fmt.Errorf("%s.%s: want a name of lower case letters, digits, _ and -: it is a path segment", section, name)
		}
		if s.provider == "" {
			s.provider, _, _ = strings.Cut(s.typ, "_")
		}
		if _, ok := f.Providers[s.provider]; !ok {
			if r.Provider != "" {
				return nil, fmt.Errorf("%s.%s: provider %q: no such provider in providers", section, name, s.provider)
			}
			return nil, fmt.Errorf("%s.%s: no provider %q, its type's prefix, in providers: name it so, or give it a provider", section, name, s.provider)
		}
		if other, ok := segments[s.segment]; ok {
			return nil, fmt.Errorf("%s: %s and %s are both served at /%s: name one otherwise, with a type", section, other, name, s.segment)
		}
		segments[s.segment] = name
		out[name] = s
	}
	return out, nil
}

// providerNames are the providers' names, sorted.
func (f configFile) providerNames() []string {
	names := make([]string, 0, len(f.Providers))
	for name := range f.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// apiName names the API: its group's first label (compute for
// /apis/compute.infrapi.io/...), whatever its providers; for another
// base_path, its only provider's name, else its providers' names. It titles
// the contract, names it in the docs page (<root>/-/openapi/<name>/v1.json)
// and names the MCP server.
func (f configFile) apiName() string {
	if group, ok := strings.CutPrefix(f.API.BasePath, "/apis/"); ok {
		group, _, _ = strings.Cut(group, "/")
		if label, _, _ := strings.Cut(group, "."); label != "" {
			return label
		}
	}
	return strings.Join(f.providerNames(), "-")
}

// resolved is the provider's configuration block, with ${VAR} replaced;
// lookup gives the environment. Only serving needs it, and its secrets.
func (p providerConfig) resolved(lookup func(string) (string, bool)) (map[string]any, error) {
	config, err := expand(p.Config, lookup)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	m, _ := config.(map[string]any) // expand turns a map into a map
	return m, nil
}

// checkNamespacePattern sets the namespace pattern, and refuses one that
// does not compile: the server compiles the contract's with Go's regexp too.
func (a *apiConfig) checkNamespacePattern() error {
	if a.NamespacePattern == "" {
		a.NamespacePattern = defaultNamespacePattern
	}
	if _, err := regexp.Compile(a.NamespacePattern); err != nil {
		return err
	}
	return nil
}

// Root is the API's root, BasePath up to {namespace}, a final /namespaces
// dropped: /apis/grafana.infrapi.io/v1 for
// /apis/grafana.infrapi.io/v1/namespaces/{namespace}. infrapi/kut serves the
// operational endpoints under it, <root>/-/healthz. Empty when {namespace}
// comes first.
func (a apiConfig) Root() string {
	before, _, _ := strings.Cut(a.BasePath, "/{namespace}")
	return strings.TrimSuffix(before, "/namespaces")
}

// check sets the base path, {provider} replaced by the only provider's
// name, and refuses what would not route: it reaches gin and the contract
// as it is.
func (a *apiConfig) check(providers []string) error {
	if a.BasePath == "" {
		if len(providers) != 1 {
			return errors.New("required with several providers: /apis/<group>/v1/namespaces/{namespace}")
		}
		a.BasePath = defaultBasePath
	}
	p := a.BasePath
	if strings.Contains(p, "{provider}") {
		if len(providers) != 1 {
			return fmt.Errorf("%q: {provider} names the only provider: not with several", a.BasePath)
		}
		p = strings.ReplaceAll(p, "{provider}", providers[0])
	}
	switch {
	case !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/":
		return fmt.Errorf("%q must start with / and be clean, without a final /", a.BasePath)
	case slices.Contains(strings.Split(p, "/"), "-"):
		return fmt.Errorf("%q: a - segment is for the operational endpoints, under the root", a.BasePath)
	}
	namespaces := 0
	for _, segment := range strings.Split(p, "/") {
		if segment == "{namespace}" {
			namespaces++
		} else if strings.ContainsAny(segment, "{}:*") {
			return fmt.Errorf("%q: segment %q: only {provider} and a whole {namespace} are replaced", a.BasePath, segment)
		}
	}
	if namespaces != 1 {
		return fmt.Errorf("%q must have {namespace} once, as a whole segment", a.BasePath)
	}
	a.BasePath = p
	if a.Root() == "" {
		return fmt.Errorf("%q: the API's root, what comes before {namespace}, must not be empty: the operational endpoints go under it", p)
	}
	return nil
}

func (t *namespacesConfig) check(providers map[string]providerConfig) error {
	if t.Idle == 0 {
		t.Idle = 10 * time.Minute
	}
	if t.MaxAge == 0 {
		t.MaxAge = time.Hour
	}
	if t.MaxProviders == 0 {
		t.MaxProviders = 20
	}
	if t.Vault.AppRoleMount == "" {
		t.Vault.AppRoleMount = "approle"
	}
	if t.Vault.Mount == "" {
		t.Vault.Mount = "secret"
	}
	switch v := t.Vault; {
	case t.Idle < 0 || t.MaxAge < 0 || t.MaxProviders < 0:
		return errors.New("idle, max_age and max_providers must be positive")
	case v.Address == "" || v.RoleID == "":
		return errors.New("vault: address and role_id are required")
	case (v.SecretID == "") == (v.SecretIDFile == ""):
		return errors.New("vault: secret_id or secret_id_file, one of them")
	}
	// The providers on namespaces.vault's path: it names the namespace,
	// and with several providers the provider.
	for name, p := range providers {
		if p.Vault != nil {
			continue
		}
		v := t.Vault
		switch {
		case v.Path == "":
			return fmt.Errorf("vault: path is required, for %s", name)
		case !strings.Contains(v.Mount, "{namespace}") && !strings.Contains(v.Path, "{namespace}"):
			return errors.New("vault: mount or path must name the namespace, as {namespace}")
		case len(providers) > 1 && !strings.Contains(v.Mount, "{provider}") && !strings.Contains(v.Path, "{provider}"):
			return errors.New("vault: mount or path must name the provider, as {provider}, with several providers: services/{provider}/{namespace}")
		}
	}
	return nil
}

// secretPlace is where provider name's secret is: its own vault's, over
// namespaces.vault's, {provider} replaced.
func (v vaultConfig) secretPlace(name string, p providerConfig) (mount, secret string) {
	mount, secret = v.Mount, v.Path
	if p.Vault != nil {
		secret = p.Vault.Path
		if p.Vault.Mount != "" {
			mount = p.Vault.Mount
		}
	}
	r := strings.NewReplacer("{provider}", name)
	return r.Replace(mount), r.Replace(secret)
}

// resolved is the Vault configuration with ${VAR} replaced; lookup gives the
// environment.
func (v vaultConfig) resolved(lookup func(string) (string, bool)) (vaultConfig, error) {
	for _, f := range []struct {
		name  string
		value *string
	}{
		{"address", &v.Address}, {"ca_cert", &v.CACert}, {"role_id", &v.RoleID}, {"secret_id", &v.SecretID},
		{"secret_id_file", &v.SecretIDFile}, {"path", &v.Path},
	} {
		x, err := expand(*f.value, lookup)
		if err != nil {
			return vaultConfig{}, fmt.Errorf("namespaces.vault.%s: %w", f.name, err)
		}
		*f.value, _ = x.(string) // expand turns a string into a string
	}
	return v, nil
}

// providerVersion is an exact version, as a provider's releases name them.
var providerVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// expand replaces ${VAR} in every string of v with the environment's VAR.
func expand(v any, lookup func(string) (string, bool)) (any, error) {
	switch v := v.(type) {
	case string:
		var missing []string
		out := os.Expand(v, func(name string) string {
			if name == "$" {
				return "$"
			}
			val, ok := lookup(name)
			if !ok {
				missing = append(missing, name)
			}
			return val
		})
		if len(missing) > 0 {
			return nil, fmt.Errorf("environment variable %s is not set", missing[0])
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys) // the same variable named first, every time
		for _, k := range keys {
			e := v[k]
			x, err := expand(e, lookup)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = x
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			x, err := expand(e, lookup)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = x
		}
		return out, nil
	}
	return v, nil
}

// authConfig protects the API with the authentication service of
// infrapi/kut's pkg/auth: every request needs a bearer token it resolves
// (POST /oauth2/userinfo), and, unless authorize is false, its RBAC allows
// the request's verb on the resource type in the namespace (pkg/auth's
// Authorize, at the check endpoint the service's discovery document
// names). The operational endpoints
// under <root>/-/ stay open.
type authConfig struct {
	// URL is the authentication service's, which resolves a token and
	// whose RBAC decides.
	URL string `yaml:"url"`
	// CacheTTL keeps a token's identity that long: 1h unless set, a
	// negative value for none. The RBAC's decisions are never kept.
	CacheTTL time.Duration `yaml:"cache_ttl"`
	// Authorize asks the RBAC for every request: true unless set.
	Authorize *bool `yaml:"authorize"`
	// API is the API group the RBAC's rules name: the <group> of a
	// base_path /apis/<group>/... unless set.
	API string `yaml:"api"`
}

// check sets the defaults; basePath is api.base_path, {provider} replaced.
func (a *authConfig) check(basePath string) error {
	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url %q: want the authentication service's http(s) URL", a.URL)
	}
	if a.Authorize == nil {
		a.Authorize = new(bool)
		*a.Authorize = true
	}
	if !*a.Authorize || a.API != "" {
		return nil
	}
	if group, ok := strings.CutPrefix(basePath, "/apis/"); ok {
		group, _, _ = strings.Cut(group, "/")
		if group != "" && group != "{namespace}" {
			a.API = group
			return nil
		}
	}
	return fmt.Errorf("api: required, the API group the RBAC's rules name: api.base_path %q does not start with /apis/<group>/", basePath)
}
