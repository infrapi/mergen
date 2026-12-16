package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	infraerrors "github.com/infrapi/kut/pkg/errors"
	"github.com/infrapi/kut/pkg/tofu"
)

// The compute API of the docs: virtual machines from two vCenters, the same
// provider twice, and their DNS records from another provider.
const testProviders = `
api:
  base_path: /apis/compute.infrapi.io/v1/namespaces/{namespace}
providers:
  vsphere_dc1:
    binary_path: ./terraform-provider-vsphere_v2.12.0
    config: {vsphere_server: vcenter-dc1.example.com}
  vsphere_dc2:
    binary_path: ./terraform-provider-vsphere_v2.12.0
    config: {vsphere_server: vcenter-dc2.example.com}
  dns:
    binary_path: ./terraform-provider-dns_v3.4.3
    config: {update: {server: ns1.example.com}}
    errors:
      - {code: already_exists, match: 'record exists', status: 409}
resources:
  vms-dc1: {type: vsphere_virtual_machine, provider: vsphere_dc1}
  vms-dc2: {type: vsphere_virtual_machine, provider: vsphere_dc2}
  records: {type: dns_a_record}
  dns_cname_record: {}
data_sources:
  dns_a_record_set: {}
`

const testProvidersNamespaces = `namespaces:
  vault:
    address: %s
    role_id: role
    secret_id: s3cret
    path: services/{provider}/{namespace}
`

func TestParseConfigProviders(t *testing.T) {
	f, err := parseConfig([]byte(testProviders), "compute.yaml")
	require.NoError(t, err)
	assert.Equal(t, map[string]served{
		"vms-dc1":          {typ: "vsphere_virtual_machine", provider: "vsphere_dc1", segment: "vms-dc1"},
		"vms-dc2":          {typ: "vsphere_virtual_machine", provider: "vsphere_dc2", segment: "vms-dc2"},
		"records":          {typ: "dns_a_record", provider: "dns", segment: "records"},
		"dns_cname_record": {typ: "dns_cname_record", provider: "dns", segment: "cname_record"},
	}, f.served, "a provider: as given, else its type's prefix; a type as the key, at the type without its prefix")
	assert.Equal(t, map[string]served{
		"dns_a_record_set": {typ: "dns_a_record_set", provider: "dns", segment: "a_record_set"},
	}, f.dataServed)
	assert.Equal(t, []string{"dns", "vsphere_dc1", "vsphere_dc2"}, f.providerNames())
	assert.Equal(t, "compute", f.apiName(), "the group's first label")
	assert.Equal(t, 10, f.Providers["dns"].Parallelism, "each provider's defaults")
}

func TestParseConfigProvidersRejects(t *testing.T) {
	const two = "providers:\n  vsphere:\n    binary_path: ./v\n  dns:\n    binary_path: ./d\n"
	const api = "api:\n  base_path: /apis/compute.infrapi.io/v1/namespaces/{namespace}\n"
	const vault = "namespaces:\n  vault: {address: http://v, role_id: r, secret_id: s, path: '%s'}\n"
	for name, src := range map[string]string{
		"no providers":           api + "resources:\n  vsphere_virtual_machine: {}\n",
		"bad provider name":      api + "providers:\n  vSphere:\n    binary_path: ./v\nresources:\n  vsphere_virtual_machine: {provider: vSphere}\n",
		"no provider for prefix": api + two + "resources:\n  google_instance: {}\n",
		"no such provider":       api + two + "resources:\n  vms: {type: vsphere_virtual_machine, provider: vsphere_dc3}\n",
		"a key, no type":         api + two + "resources:\n  vms: {}\n",
		"bad name":               api + two + "resources:\n  VMs: {type: vsphere_virtual_machine}\n",
		"a segment twice":        api + two + "resources:\n  vsphere_record: {}\n  dns_record: {}\n",
		"a name twice, typed":    api + two + "resources:\n  vms: {type: vsphere_virtual_machine}\n  vsphere_vms: {}\n",
		"no base_path":           two + "resources:\n  vsphere_virtual_machine: {}\n",
		"{provider}, several":    "api:\n  base_path: /{provider}/v1/namespaces/{namespace}\n" + two + "resources:\n  vsphere_virtual_machine: {}\n",
		"no {provider} in vault": api + two + "resources:\n  vsphere_virtual_machine: {}\n" + strings.Replace(vault, "%s", "services/{namespace}", 1),
		"own vault, no namespaces": api + "providers:\n  dns:\n    binary_path: ./d\n    vault: {path: services/dns}\n" +
			"resources:\n  dns_a_record: {}\n",
		"a bridge, no provider": api + two + "resources:\n  vsphere_virtual_machine: {}\n" +
			"mcp:\n  bridges:\n    - {name: g, url: http://x, tools: [{match: x, resource: mcp-y}]}\n",
		"a provider's bad error rule": api + "providers:\n  dns:\n    binary_path: ./d\n    errors: [{code: x, match: '(', status: 409}]\n" +
			"resources:\n  dns_a_record: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(src), "compute.yaml")
			assert.Error(t, err)
			assert.NotContains(t, err.Error(), "yaml: line", "refused by its rule, not by its syntax")
		})
	}
}

// Each provider reads its own secret, {provider} its name: a namespace
// without one is a 404 on that provider only; a provider's own path without
// {namespace} is one secret every namespace shares.
func TestProvidersSecrets(t *testing.T) {
	fv, srv := newFakeVault(t)
	fv.secrets["/v1/secret/data/services/vsphere_dc1/acme"] = map[string]any{"user": "acme-dc1"}
	fv.secrets["/v1/secret/data/services/dns"] = map[string]any{"key_secret": "shared"}
	// dns's secret, every namespace's
	src := strings.Replace(testProviders, "    config: {update: {server: ns1.example.com}}\n",
		"    config: {update: {server: ns1.example.com}}\n    vault: {path: services/dns}\n", 1)
	f, err := parseConfig([]byte(src+strings.Replace(testProvidersNamespaces, "%s", srv.URL, 1)), "compute.yaml")
	require.NoError(t, err)

	sp, err := startProviders(context.Background(), f)
	require.NoError(t, err)
	defer func() { assert.NoError(t, sp.close()) }()
	assert.Len(t, sp.pools, 3, "a pool per provider: a process per provider and namespace")

	ctx := context.Background()
	c, err := sp.configs["vsphere_dc1"].of(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"vsphere_server": "vcenter-dc1.example.com", "user": "acme-dc1"}, c, "its config, the secret over it")

	_, err = sp.configs["vsphere_dc2"].of(ctx, "acme")
	assert.Equal(t, http.StatusNotFound, infraerrors.ErrorCode(err), "no secret for dc2: acme does not reach it")

	for _, ns := range []string{"acme", "beta"} {
		c, err = sp.configs["dns"].of(ctx, ns)
		require.NoError(t, err, ns)
		assert.Equal(t, "shared", c["key_secret"], "one secret for every namespace")
	}
	assert.Equal(t, 1, fv.logins, "one login for every provider")
}

// recorder is a provider that tells which types it was asked about.
type recorder struct {
	*fakeProvider
	types []string
}

func (r *recorder) Create(ctx context.Context, rt string, config map[string]any) (tofu.Resource, error) {
	r.types = append(r.types, rt)
	return r.fakeProvider.Create(ctx, rt, config)
}

func (r *recorder) Import(ctx context.Context, rt, id string) (tofu.Resource, error) {
	r.types = append(r.types, rt)
	return r.fakeProvider.Import(ctx, rt, id)
}

func (r *recorder) ReadDataSource(ctx context.Context, ds string, config map[string]any) (map[string]any, error) {
	r.types = append(r.types, ds)
	return r.fakeProvider.ReadDataSource(ctx, ds, config)
}

// A resource goes to its provider, with its type; the contract names each
// resource by its name; a provider's error rules apply to its resources
// only.
func TestHandlersProviders(t *testing.T) {
	f, err := parseConfig([]byte(testProviders), "compute.yaml")
	require.NoError(t, err)
	sources := map[string]schemaSource{
		"vsphere_dc1": fakeSchemas{"vsphere_virtual_machine": folder},
		"vsphere_dc2": fakeSchemas{"vsphere_virtual_machine": folder},
		"dns": fakeSchemas{"dns_a_record": folder, "dns_cname_record": folder, "dns_a_record_set": {Attributes: map[string]tofu.Attribute{
			"host": {Usage: tofu.UsageRequired, Type: cty.String},
			"id":   {Usage: tofu.UsageComputed, Type: cty.String},
		}}},
	}
	a, contract, err := build(f, "compute.yaml", sources)
	require.NoError(t, err)

	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(contract, &doc))
	const base = "/apis/compute.infrapi.io/v1/namespaces/{namespace}/"
	for _, p := range []string{"vms-dc1", "vms-dc2", "records", "cname_record", "a_record_set"} {
		assert.Contains(t, doc.Paths, base+p)
	}
	var post struct {
		Summary string `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(doc.Paths[base+"vms-dc1"]["post"], &post))
	assert.Equal(t, "Create a vms-dc1 (vsphere_virtual_machine, by vsphere_dc1)", post.Summary)

	rs := map[string]*recorder{}
	sets := map[string]providerSet{}
	for _, name := range f.providerNames() {
		rs[name] = &recorder{fakeProvider: newFakeProvider()}
		sets[name] = providerSet{providers: newShared(rs[name], 10), timeout: time.Minute}
	}
	gin.SetMode(gin.TestMode)
	e := gin.New()
	newHandlers(a, sets).routes(e)
	do := func(method, path, body string) int {
		req := httptest.NewRequest(method, "/apis/compute.infrapi.io/v1/namespaces/acme/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	const folderBody = `{"title":"web-1","permission":[{"role":"Viewer"}]}`
	assert.Equal(t, http.StatusCreated, do(http.MethodPost, "vms-dc1", folderBody))
	assert.Equal(t, http.StatusCreated, do(http.MethodPost, "records", folderBody))
	assert.Equal(t, http.StatusNotFound, do(http.MethodGet, "vms-dc2/1", ""), "dc1's vm 1 is no vm of dc2")
	assert.Equal(t, http.StatusOK, do(http.MethodGet, "a_record_set?host=web-1", ""))
	assert.Equal(t, []string{"vsphere_virtual_machine"}, rs["vsphere_dc1"].types)
	assert.Equal(t, []string{"vsphere_virtual_machine"}, rs["vsphere_dc2"].types)
	assert.Equal(t, []string{"dns_a_record", "dns_a_record_set"}, rs["dns"].types)

	failed := infraerrors.Wrap(errors.New("record exists"), http.StatusBadGateway, "tofu.Provider.Create", "apply")
	rs["dns"].err, rs["vsphere_dc1"].err = failed, failed
	assert.Equal(t, http.StatusConflict, do(http.MethodPost, "records", folderBody), "dns's own error rule")
	assert.Equal(t, http.StatusBadGateway, do(http.MethodPost, "vms-dc1", folderBody), "not vsphere's")
}

// A provider that does not start is an error, the ones started before it
// stopped: no panic on the way out.
func TestStartProvidersFails(t *testing.T) {
	f, err := parseConfig([]byte(testProviders), "compute.yaml")
	require.NoError(t, err)
	sp, err := startProviders(context.Background(), f)
	assert.Nil(t, sp)
	assert.ErrorContains(t, err, "providers.dns")
}

// The API is named after its group, with one provider as with several: the
// contract's title, its name in the docs page, the MCP server's.
func TestAPIName(t *testing.T) {
	for src, want := range map[string]string{
		"api:\n  base_path: /apis/compute.infrapi.io/v1/namespaces/{namespace}\nproviders:\n  grafana: {binary_path: ./g}\nresources:\n  grafana_folder: {}\n":             "compute",
		"providers:\n  grafana: {binary_path: ./g}\nresources:\n  grafana_folder: {}\n":                                                                                    "grafana",
		"api:\n  base_path: /v1/namespaces/{namespace}\nproviders:\n  vsphere: {binary_path: ./v}\n  dns: {binary_path: ./d}\nresources:\n  vsphere_virtual_machine: {}\n": "dns-vsphere",
	} {
		f, err := parseConfig([]byte(src), "x.yaml")
		require.NoError(t, err)
		assert.Equal(t, want, f.apiName(), src)
	}

	f, err := parseConfig([]byte("api:\n  base_path: /apis/compute.infrapi.io/v1/namespaces/{namespace}\nproviders:\n  grafana: {binary_path: ./g}\nresources:\n  grafana_folder: {}\n"), "x.yaml")
	require.NoError(t, err)
	_, contract, err := build(f, "x.yaml", map[string]schemaSource{"grafana": fakeSchemas{"grafana_folder": folder}})
	require.NoError(t, err)
	var doc struct {
		Info struct{ Title, Description string } `json:"info"`
	}
	require.NoError(t, json.Unmarshal(contract, &doc))
	assert.Equal(t, "compute", doc.Info.Title)
	assert.Equal(t, "Generated from the resource schemas of the providers grafana.", doc.Info.Description)
}
