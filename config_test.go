package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infraerrors "github.com/infrapi/kut/pkg/errors"
	"github.com/infrapi/kut/pkg/tofu"
)

const testConfig = `
providers:
  grafana:
    binary_path: providers/registry.terraform.io/grafana/grafana/4.35.0/linux_amd64/terraform-provider-grafana_v4.35.0
    config:
      url: http://grafana:3000
      auth: ${GRAFANA_AUTH}
      retry_status_codes: ["429", "${RETRY_ON}"]
      note: costs $$5
resources:
  grafana_team: {}
  grafana_folder: {}
`

func TestParseConfig(t *testing.T) {
	f, err := parseConfig([]byte(testConfig), "grafana.yaml")
	require.NoError(t, err)
	assert.Equal(t, map[string]served{
		"grafana_folder": {typ: "grafana_folder", provider: "grafana", segment: "folder"},
		"grafana_team":   {typ: "grafana_team", provider: "grafana", segment: "team"},
	}, f.served, "a type as the key: by its prefix's provider, at the type without it")
	p := f.Providers["grafana"]
	assert.Equal(t, "${GRAFANA_AUTH}", p.Config["auth"], "the environment is read only to serve")
	assert.Equal(t, 10, p.Parallelism)
	assert.Equal(t, 10*time.Minute, p.Timeout)
	assert.Equal(t, "/grafana/v1/namespaces/{namespace}", f.API.BasePath, "{provider}, the only provider")
	assert.Equal(t, "grafana", f.apiName(), "the provider's name, for a base_path without /apis/<group>/")

	env := map[string]string{"GRAFANA_AUTH": "admin:s3cret", "RETRY_ON": "5xx"}
	config, err := p.resolved(func(name string) (string, bool) { v, ok := env[name]; return v, ok })
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"url":                "http://grafana:3000",
		"auth":               "admin:s3cret",
		"retry_status_codes": []any{"429", "5xx"},
		"note":               "costs $5",
	}, config)

	_, err = p.resolved(func(string) (string, bool) { return "", false })
	assert.ErrorContains(t, err, "GRAFANA_AUTH")
}

func TestParseConfigSettings(t *testing.T) {
	f, err := parseConfig([]byte("providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana_v4.35.0\n    parallelism: 2\n    timeout: 90s\nresources:\n  grafana_folder: {}\n"), "grafana.yaml")
	require.NoError(t, err)
	assert.Equal(t, 2, f.Providers["grafana"].Parallelism)
	assert.Equal(t, 90*time.Second, f.Providers["grafana"].Timeout)
}

func TestParseConfigRejects(t *testing.T) {
	for name, src := range map[string]string{
		"empty":                   "",
		"no binary_path":          "resources:\n  grafana_folder: {}\n",
		"no resources":            "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\n",
		"types, now resources":    "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\ntypes:\n  grafana_folder: {}\n",
		"provider, now providers": "provider:\n  binary_path: ./terraform-provider-grafana\nresources:\n  grafana_folder: {}\n",
		"unknown key":             "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\n    path: x\nresources:\n  grafana_folder: {}\n",
		"no parallelism":          "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\n    parallelism: -1\nresources:\n  grafana_folder: {}\n",
		"not a duration":          "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\n    timeout: soon\nresources:\n  grafana_folder: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(src), "grafana.yaml")
			assert.Error(t, err)
		})
	}
}

type fakeSchemas map[string]tofu.Block

func (f fakeSchemas) ResourceTypes() []string {
	names := make([]string, 0, len(f))
	for name := range f {
		names = append(names, name)
	}
	return names
}

func (f fakeSchemas) ResourceSchema(resourceType string) (tofu.Block, error) {
	b, ok := f[resourceType]
	if !ok {
		return tofu.Block{}, infraerrors.NotFound("no resource type %q", resourceType)
	}
	return b, nil
}

// The fake's data sources are its resource types, schema for schema.
func (f fakeSchemas) DataSourceTypes() []string { return f.ResourceTypes() }

func (f fakeSchemas) DataSourceSchema(dataSource string) (tofu.Block, error) {
	b, ok := f[dataSource]
	if !ok {
		return tofu.Block{}, infraerrors.NotFound("no data source %q", dataSource)
	}
	return b, nil
}

func TestLoadSchemasUnknownType(t *testing.T) {
	_, err := loadSchemas(map[string]schemaSource{"grafana": fakeSchemas{"grafana_folder": folder}},
		map[string]served{"grafana_foldr": {typ: "grafana_foldr", provider: "grafana", segment: "foldr"}})
	assert.ErrorContains(t, err, `resources.grafana_foldr: provider grafana has no resource type "grafana_foldr" (it has 1, e.g. [grafana_folder])`)
}

func TestParseConfigNamespaces(t *testing.T) {
	f, err := parseConfig([]byte(`
providers:
  grafana:
    binary_path: ./terraform-provider-grafana
namespaces:
  vault:
    address: ${VAULT_ADDR}
    role_id: ${VAULT_ROLE_ID}
    secret_id_file: /run/secrets/vault-secret-id
    path: mergen/grafana/{namespace}
resources:
  grafana_folder: {}
`), "grafana.yaml")
	require.NoError(t, err)
	require.NotNil(t, f.Namespaces)
	assert.Equal(t, namespacesConfig{Idle: 10 * time.Minute, MaxAge: time.Hour, MaxProviders: 20, Vault: vaultConfig{
		Address: "${VAULT_ADDR}", AppRoleMount: "approle", RoleID: "${VAULT_ROLE_ID}",
		SecretIDFile: "/run/secrets/vault-secret-id", Mount: "secret", Path: "mergen/grafana/{namespace}",
	}}, *f.Namespaces)

	env := map[string]string{"VAULT_ADDR": "https://vault:8200", "VAULT_ROLE_ID": "role"}
	v, err := f.Namespaces.Vault.resolved(func(name string) (string, bool) { s, ok := env[name]; return s, ok })
	require.NoError(t, err)
	assert.Equal(t, "https://vault:8200", v.Address)
	assert.Equal(t, "role", v.RoleID)

	_, err = f.Namespaces.Vault.resolved(func(string) (string, bool) { return "", false })
	assert.ErrorContains(t, err, "namespaces.vault.address: environment variable VAULT_ADDR is not set")
}

func TestParseConfigNamespacesRejects(t *testing.T) {
	const head = "providers:\n  grafana:\n    binary_path: ./terraform-provider-grafana\nresources:\n  grafana_folder: {}\nnamespaces:\n"
	for name, src := range map[string]string{
		"no vault":      "  idle: 5m\n",
		"no namespace":  "  vault: {address: http://vault, role_id: r, secret_id: s, mount: kv, path: grafana}\n",
		"no secret":     "  vault: {address: http://vault, role_id: r, path: 'x/{namespace}'}\n",
		"two secrets":   "  vault: {address: http://vault, role_id: r, secret_id: s, secret_id_file: f, path: 'x/{namespace}'}\n",
		"negative idle": "  idle: -1m\n  vault: {address: http://vault, role_id: r, secret_id: s, path: 'x/{namespace}'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(head+src), "grafana.yaml")
			assert.Error(t, err)
		})
	}
}

func TestParseConfigBasePath(t *testing.T) {
	src := func(basePath string) []byte {
		return fmt.Appendf(nil, "api:\n  base_path: %q\nproviders:\n  grafana:\n    binary_path: ./terraform-provider-grafana_v4.35.0\nresources:\n  grafana_folder: {}\n", basePath)
	}
	for basePath, want := range map[string]string{
		"":                        "/grafana/v1/namespaces/{namespace}",
		"/{provider}/{namespace}": "/grafana/{namespace}",
		"/infra/x-{provider}/v2/{namespace}/stacks": "/infra/x-grafana/v2/{namespace}/stacks",
	} {
		f, err := parseConfig(src(basePath), "grafana.yaml")
		require.NoError(t, err, basePath)
		assert.Equal(t, want, f.API.BasePath)
	}
	for name, basePath := range map[string]string{
		"not absolute":    "grafana/{namespace}",
		"final slash":     "/grafana/{namespace}/",
		"not clean":       "/grafana//{namespace}",
		"root":            "/",
		"no namespace":    "/grafana/v1",
		"twice":           "/{namespace}/{namespace}",
		"part of segment": "/orgs/ns-{namespace}",
		"other parameter": "/{region}/{namespace}",
		"gin parameter":   "/:region/{namespace}",
		"operational":     "/-/{namespace}",
		"- segment":       "/grafana/-/{namespace}",
		"no root":         "/{namespace}/grafana",
	} {
		_, err := parseConfig(src(basePath), "grafana.yaml")
		assert.ErrorContains(t, err, "api.base_path", name)
	}
}

func TestParseConfigNamespacePattern(t *testing.T) {
	src := func(pattern string) []byte {
		return fmt.Appendf(nil, "api:\n  namespace_pattern: %q\nproviders:\n  grafana:\n    binary_path: ./terraform-provider-grafana_v4.35.0\nresources:\n  grafana_folder: {}\n", pattern)
	}
	for pattern, want := range map[string]string{
		"":                defaultNamespacePattern,
		`^[A-Za-z0-9.]+$`: `^[A-Za-z0-9.]+$`,
	} {
		f, err := parseConfig(src(pattern), "grafana.yaml")
		require.NoError(t, err, pattern)
		assert.Equal(t, want, f.API.NamespacePattern)
	}
	_, err := parseConfig(src(`^[a-z`), "grafana.yaml")
	assert.ErrorContains(t, err, "api.namespace_pattern")

	re := regexp.MustCompile(defaultNamespacePattern)
	for _, ns := range []string{"core", "testv4_sandbox", "team-a", "0"} {
		assert.True(t, re.MatchString(ns), ns)
	}
	for _, ns := range []string{"", "Core", "-a", "_a", "a/b", "a.b", strings.Repeat("a", 64)} {
		assert.False(t, re.MatchString(ns), ns)
	}
}

func TestParseConfigAuth(t *testing.T) {
	src := func(basePath, auth string) []byte {
		return fmt.Appendf(nil, "api:\n  base_path: %q\nauth:\n%sproviders:\n  grafana:\n    binary_path: ./terraform-provider-grafana_v4.35.0\nresources:\n  grafana_folder: {}\n", basePath, auth)
	}
	f, err := parseConfig(src("/apis/grafana.infrapi.io/v1/namespaces/{namespace}", "  url: https://auth.example.com\n"), "grafana.yaml")
	require.NoError(t, err)
	assert.True(t, *f.Auth.Authorize, "the RBAC is asked unless authorize is false")
	assert.Equal(t, "grafana.infrapi.io", f.Auth.API, "the group of base_path")

	f, err = parseConfig(src("/grafana/v1/namespaces/{namespace}", "  url: https://auth.example.com\n  api: grafana.infrapi.io\n  cache_ttl: 5m\n"), "grafana.yaml")
	require.NoError(t, err)
	assert.Equal(t, "grafana.infrapi.io", f.Auth.API)
	assert.Equal(t, 5*time.Minute, f.Auth.CacheTTL)

	f, err = parseConfig(src("/grafana/v1/namespaces/{namespace}", "  url: https://auth.example.com\n  authorize: false\n"), "grafana.yaml")
	require.NoError(t, err)
	assert.False(t, *f.Auth.Authorize)

	for name, c := range map[string][2]string{
		"no url":      {"/apis/grafana.infrapi.io/v1/namespaces/{namespace}", "  api: x\n"},
		"not a URL":   {"/apis/grafana.infrapi.io/v1/namespaces/{namespace}", "  url: auth.example.com\n"},
		"no group":    {"/grafana/v1/namespaces/{namespace}", "  url: https://auth.example.com\n"},
		"group is ns": {"/apis/{namespace}/v1", "  url: https://auth.example.com\n"},
	} {
		_, err := parseConfig(src(c[0], c[1]), "grafana.yaml")
		assert.ErrorContains(t, err, "auth:", name)
	}
}

func TestAPIConfigRoot(t *testing.T) {
	for basePath, want := range map[string]string{
		"/grafana/v1/namespaces/{namespace}":                 "/grafana/v1",
		"/apis/grafana.infrapi.io/v1/namespaces/{namespace}": "/apis/grafana.infrapi.io/v1",
		"/orgs/{namespace}":                                  "/orgs",
		"/orgs/{namespace}/folders":                          "/orgs",
		"/namespaces/{namespace}":                            "",
	} {
		assert.Equal(t, want, apiConfig{BasePath: basePath}.Root(), basePath)
	}
}
