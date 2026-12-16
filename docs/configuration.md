---
title: Configuration
description: The YAML file per API, with its providers, the binary each runs and its configuration, the resources to expose and the rules over them.
weight: 40
---

# Configuration

```yaml
# api:
#   base_path: /{provider}/v1/namespaces/{namespace}   # the paths' start, as by default with one provider;
#                                                      # {namespace} is required. What comes before it, a final
#                                                      # /namespaces dropped, is the root: the service's own
#                                                      # endpoints are under <root>/-/
#   namespace_pattern: '^[a-z0-9][a-z0-9_-]{0,62}$'    # what a namespace matches, as by default; anchored
providers:
  foreman:                         # its types' prefix: foreman_host is its
    source: terraform-coop/foreman # [host/]namespace/type, installed (see Providers)
    version: 0.7.0                 # exact
    # binary_path: providers/.../terraform-provider-foreman_v0.7.0   # instead of source and version
    # parallelism: 10              # requests at a process of the provider at once; the others wait
    # timeout: 10m                 # bound on a create, update or delete
    # errors: […]                  # its own error rules, before the top-level ones
    config:                        # the provider block, as in Terraform
      server_hostname: ${FOREMAN_HOSTNAME}          # ${VAR} from the environment, when serving
      client_password: ${FOREMAN_CLIENT_PASSWORD}   # $$ is a $
# auth:                            # a bearer token, and the RBAC's leave (see Authentication)
#   url: https://auth.example.com
resources:
  foreman_host:                    # a type as the key: served at /host, the type without its prefix
    attributes: {…}                # rules, see below
  subnets:                         # a name of your own: served at /subnets
    type: foreman_subnet
errors: […]                        # see below
```

`resources` names every resource to expose. A resource's key is its name in
the API: its path segment, and the resource the RBAC grants. A key that is a
type, `foreman_host`, is served at the type without its prefix, `/host`;
another key, `subnets`, needs its `type`. Two resources served at the same
path are refused at start.

`gen` does not read the environment; `serve` stops if a variable a
provider's `config` names is not set. Server settings (address, logs) stay
in `INFRAPI_*` variables, as for any service on Kut.

See [Providers](install.md#providers), [Authentication](authentication.md),
[Namespaces](namespaces.md), [Data sources](data-sources.md) and
[Rules](rules.md) for each section of the file.

## Several providers

An API may group resources that different providers manage, for different
needs, with no ordering between them: virtual machines from the vSphere
provider, their DNS records from the DNS provider, and the machines of two
datacenters, each its own vCenter.

```yaml
api:
  base_path: /apis/compute.infrapi.io/v1/namespaces/{namespace}   # required with several providers
providers:
  vsphere_dc1:
    source: hashicorp/vsphere
    version: 2.12.0
    config: {vsphere_server: vcenter-dc1.example.com}
  vsphere_dc2:
    source: hashicorp/vsphere
    version: 2.12.0
    config: {vsphere_server: vcenter-dc2.example.com}
  dns:
    source: hashicorp/dns
    version: 3.4.3
    config: {update: {server: ns1.example.com}}
resources:
  vms-dc1: {type: vsphere_virtual_machine, provider: vsphere_dc1}
  vms-dc2: {type: vsphere_virtual_machine, provider: vsphere_dc2}
  records: {type: dns_a_record}            # by dns, its type's prefix
```

- **A resource's provider** is its `provider`; else the entry named as its
  type's prefix (`dns_a_record`, `dns`); else it is refused at start.
- **The same provider twice**, two vCenters here, is two entries with the
  same `source`: the same type served under two names, `vms-dc1` and
  `vms-dc2`, so a role may grant one datacenter and not the other.
- **Each provider** has its own processes, `parallelism`, `timeout` and
  `errors`: a provider that cannot start makes only its own resources
  unavailable.
- **One contract**: every provider's resources, one Swagger UI, one set of
  MCP tools, one spec for Kayra.
- **No references between providers**, a record's address from a machine's,
  as Terraform's graph resolves them: each request is about one resource,
  and the caller chains requests if it needs to.

With namespaces, each provider reads its own secret: see
[Namespaces](namespaces.md#several-providers).

## From provider to providers

`provider:` is now `providers:`. A file with one provider moves its block
under its types' prefix, and keeps its resources, paths and namespaces as
they are: with one provider, `{provider}` is not required in
`namespaces.vault.path`.

```yaml
# before                          # after
provider:                         providers:
  source: grafana/grafana           grafana:
  version: 4.35.0                     source: grafana/grafana
  config: {...}                       version: 4.35.0
                                      config: {...}
```

`provider.name` is gone: an entry's name is its types' prefix, or its
resources name it with `provider`.
