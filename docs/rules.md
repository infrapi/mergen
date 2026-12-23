---
title: Rules
description: Rules over the provider's schemas, error rules mapping provider failures to HTTP errors, and CEL expressions.
weight: 80
---

# Rules

Rules lay over the provider's schemas what a Terraform module adds around a
bare resource, and say which HTTP error a provider's failure stands for:

```yaml
resources:
  foreman_host:
    attributes:
      name:
        pattern: '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'
      provision_method:
        enum: [build, image]
      enable_bmc:
        hidden: true                      # not the caller's choice
  foreman_domain:
    attributes:
      fullname:
        default: spec.name                # when the caller sends none
  grafana_folder:
    attributes:
      org_id:
        value: ns                         # the service's, not the caller's
        hidden: true                      # nor shown to them
```

| setting | contract | request |
|---|---|---|
| `value` | attribute removed: sending it is a 400 | set by the service; a resource whose state holds another value is another namespace's (404) |
| `default` | optional, `x-default` and the description name the expression | used when the attribute is absent; on an update the current value wins, so a rename keeps the uid |
| `pattern`, `minLength`, `maxLength`, `enum` | added to the attribute's schema | checked by the contract, and on a default's result |
| `hidden` | attribute removed from request and response | sending it is a 400; the provider's default applies, or the rule's `value`/`default` |
| `ignore_drift` | unchanged | left out of a [dry run](dry-run.md)'s changes: an attribute the provider cannot read back, which would always differ; the only rule allowed on a computed attribute |
| `description` | replaces the provider's | |

An unknown key, a misspelt `maxlength` included, stops the service.

## Nested blocks

A dotted path reaches an attribute inside nested blocks or nested
attributes, each segment a block's or an attribute's name:

```yaml
resources:
  compute_instance:
    attributes:
      boot_disk.encryption.kms_key:            # boot_disk and encryption: one object each
        value: '"projects/platform/keys/" + ns'
      network_interface.address:               # network_interface: a list
        pattern: '^10\.'
      network_interface.access_config.tier:
        default: '"standard"'
```

A rule applies to the attribute in each object of the blocks on its path:

| setting | in a block of one object | in a repeated block (list, set, map) |
|---|---|---|
| `pattern`, `minLength`, `maxLength`, `enum`, `description`, `hidden`, `ignore_drift` | yes | yes, in each object |
| `default` | yes | yes, in each object the request holds; it creates none, but see below |
| `value` | yes; it creates the objects on its path the request lacks | refused at start |

A block of one object is a single or a group, or a list or set of at most
one, as SDKv2 providers write a single block. `value` decides which
namespace a resource belongs to, which a repeated block would leave
unclear. As it creates the optional blocks on its path, their other
required attributes and blocks need a `value` or a `default`; a block the
contract requires is in every request and never created, unless the block
it is in may be. A data source takes no dotted
path, its arguments coming in the query. On an update, the current value
wins over a default in a block of one object or in a map's object of the
same key; a list's objects are not matched with the request's.

A block the provider requires, of one object at least (`MinItems` 0 or
1), whose rules give everything it requires, a `value` or a `default` on
each required attribute and block, is optional in the contract: when the
request leaves it out, it is created and the rules fill it.

```yaml
resources:
  compute_instance:
    attributes:
      metadata.name:          # metadata: required, its one required attribute name
        default: '"vm-" + ns'
```

A request without `metadata` gets `[{"name": "vm-acme"}]`, the
provider's own defaults added to it; one with `metadata: [{"zone": "b"}]`
gets the name too.

### A whole block

A path that ends on a block takes `default`, `hidden` and `description`
only; one that ends on a nested attribute, an object or a collection of
objects in the provider's schema, takes `ignore_drift` too. Neither takes
`value`, nor what checks a string:

```yaml
resources:
  compute_instance:
    attributes:
      scheduling:                    # given when the request has none
        default: '[{"preemptible": false, "maintenance": "migrate"}]'
      scheduling.maintenance:        # the rules under it apply to the default too
        enum: [migrate, terminate]
      boot_disk.debug_console:       # no caller sets it, no answer shows it
        hidden: true
```

- `default` gives the block when the request has none: absent, `null`, an
  empty list or map. Its form is the block's in JSON: a list for a list or
  a set, a single block of SDKv2 included, an object for a single, a map
  for a map. A request that gives the block keeps it whole, with no merge;
  on an update, the current block wins. A required block with a default is
  optional in the contract.
- A nested attribute's `default` and `hidden` work the same way.
- `hidden` leaves the block out of the contract, so a request that sends
  it is refused, and out of the answer and the dry run. A required block is
  hidden only with a default.
- The start checks a default's form, and the attributes and blocks its
  objects require, unless a rule under the block gives them; one that
  reads `ns` is evaluated for a sample namespace. One that reads
  `spec.<attribute>` is checked when a request gives it: what it lacks is
  an error of the API's configuration, a 500, not the caller's.

## Types

The start checks that a `value` or a `default` gives what the attribute
takes, as the provider decodes JSON: a string takes a number or a bool too,
a number or a bool a string only if it reads as one. An expression that
reads no variable is evaluated at start, its result also checked against
the rule's constraints; what reads `spec.<attribute>` is only known per
request.

| | |
|---|---|
| `value: '587'` on a string | started: the provider takes `"587"` |
| `default: '"5"'` on a number | started |
| `value: ns` on a bool | stops: gives a string, the attribute is bool |
| `default: '["5m"]'` on a string | stops: which is no string |
| `default: '"root"'` with `pattern: '@example\.com$'` | stops: does not match |
| `default: '[{"preemptible": false}]'` on `scheduling`, whose `maintenance` is required | stops: gives no maintenance, which scheduling needs |

## Errors

`pkg/tofu` classifies what it can: a configuration the provider refuses is a
422 `invalid_configuration`, a change that needs replacing the resource a 409
`replace_required`, an unknown id a 404. Any other failure is a 502, with the
provider's text. The `errors` list matches that text with regular
expressions, in order, and gives the HTTP error it stands for; one none
matches stays a 502 `upstream_error`:

```yaml
errors:
  - code: already_exists                       # the problem's "code"
    match: 'statusCode: \[422\][\s\S]*has already been taken'
    status: 409
  - code: upstream_unavailable
    match: connection refused|no such host
    status: 503
    retryable: true
```

In single quotes, YAML keeps backslashes as they are: `'\('` is the regular
expression `\(`. `title` defaults to the status's text.

Tested with Grafana: see [Testing](testing.md#error-rules-with-grafana).

## Expressions

`value` and `default` are [CEL](https://cel.dev) expressions, the language of
Kubernetes' `x-kubernetes-validations`, with its strings and regex
extensions:

| | |
|---|---|
| `spec.title.replace(" ", "-")` | `Platform Team` → `Platform-Team` |
| `spec.title.lowerAscii()` | lower case |
| `"%s-%s".format([namespace, spec.title])` | formatting |
| `regex.replace(spec.title, "[^a-z]", "_")` | regular expressions |
| `has(spec.uid) ? spec.uid : "none"` | whether the caller sent an attribute |

`value` reads `ns`, the namespace, only (CEL reserves the word `namespace`); `default` reads `ns` and `spec.<attribute>`.
JSON numbers are doubles in CEL, which does not mix them with integers:
`spec.size + 1.0`, not `spec.size + 1`. The file is checked against the
schemas at start: a type the provider does not have, an unknown or computed
attribute, an expression that does not compile or reads anything else stops
the service.

No contract is kept in the repository: the service generates it at start
from the file and the provider's schemas, and serves it at
`<root>/-/openapi/<api>/v1.json` and in Swagger UI at `<root>/-/docs`,
`<root>` being `/<provider>/v1` by default (see [configuration](configuration.md)).
`<api>`, the contract's title, is the API group's first label
(`compute` for `/apis/compute.infrapi.io/v1/...`), or for another
`base_path` the provider's name. `mergen gen`
writes it without starting the service, or checks a file before it is
deployed: it fails as the service would.
