---
title: Install
description: Install Mergen from release packages or its container image, lay out its files under /etc/mergen and install providers from a network mirror.
weight: 30
---

# Install

`mergen` is published on every
[release](https://github.com/infrapi/mergen/releases) for Linux: an
archive per architecture (`mergen_<version>_linux_<arch>`), RPM and DEB
packages, with `checksums.txt`. Install it with
[bin](https://github.com/marcosnils/bin/), which picks the archive matching
your OS and architecture, puts the binary on your `PATH` and tracks it for
`bin update`:

```bash
bin install github.com/infrapi/mergen ~/.local/bin/mergen
mergen version
```

## Or the rpm and deb packages

A package holds the binary and a systemd template, an instance per provider,
run as the `mergen` user:

| File | What |
|---|---|
| `/etc/mergen/<provider>.yaml` | the provider's file: `provider.source` and `version`, or `binary_path` absolute |
| `/etc/mergen/terraformrc` | where providers are installed from and to, if by `source` (`TF_CLI_CONFIG_FILE`); `plugin_cache_dir` under `/var/lib/mergen`, the only directory the service writes |
| `/etc/mergen/<provider>.env` | `INFRAPI_APP_*`, its own listen port |
| `/etc/mergen/<provider>.secrets` | what `${VAR}` reads, such as `FOREMAN_CLIENT_PASSWORD`; 0600 root, read by systemd |
| `/etc/mergen/<provider>.vault-secret-id` | namespace mode, if `secret_id_file` names it; 0640 `root:mergen` |

None is shipped, and nothing in the package names a provider:
`/usr/share/doc/mergen/examples/` has an `.env` and a `.secrets`, and a
provider's file starts from this repository's `examples/`. The provider's
binary is not in the package either: Mergen installs it, or `binary_path`
names one already there.

## Or the container image

Every release also publishes an image, `ghcr.io/infrapi/mergen`, for
`linux/amd64` and `linux/arm64`, tagged with the version
(`<major>.<minor>.<patch>`), its minor (`<major>.<minor>`) and `latest`: pin
one of the first two in a deployment. It runs as an unprivileged user (uid
10001). A container serves one provider, as a systemd instance does, and
reads:

| Path | What |
|---|---|
| `/etc/mergen/mergen.yaml` | the provider's file (`serve -config`, the default command) |
| `/etc/mergen/mergen.env` | `INFRAPI_APP_*` (`INFRAPI_CONFIG_DOTENV_FILE`): `INFRAPI_APP_LISTEN_ADDRESS="0.0.0.0:8080"` to be reached from outside the container |
| `/etc/mergen/terraformrc` | `TF_CLI_CONFIG_FILE`: the image's has `plugin_cache_dir` and no mirror; mount yours with a `network_mirror` to install providers by `source` |
| `/var/lib/mergen` | a volume: the installed providers, kept across restarts |

What `${VAR}` reads, the `.secrets` of a package, goes in the container's
environment (`--env-file`).

```bash
podman run --rm \
  -v ./grafana.yaml:/etc/mergen/mergen.yaml:ro,z \
  -v ./grafana.env:/etc/mergen/mergen.env:ro,z \
  -v ./terraformrc:/etc/mergen/terraformrc:ro,z \
  -v mergen-providers:/var/lib/mergen \
  --env-file ./grafana.secrets -p 8080:8080 ghcr.io/infrapi/mergen:latest
```

## Or with Go

With Go 1.27.4 or later:

```bash
go install github.com/infrapi/mergen@latest
```

<details>
<summary>Building from source instead</summary>

```bash
git clone https://github.com/infrapi/mergen && cd mergen
go build -o mergen .
```

</details>

## Providers

With `provider.source` and `provider.version`, Mergen installs the
provider as `terraform init` does, from Terraform's CLI configuration: the
file `TF_CLI_CONFIG_FILE` names (`~/.terraformrc` otherwise).

```hcl
plugin_cache_dir = "/var/lib/mergen/providers"
provider_installation {
  network_mirror {
    url = "https://mirror.example.com/providers/"
  }
}
credentials "mirror.example.com" {
  token = "..."                    # or TF_TOKEN_mirror_example_com
}
```

- A version already in `plugin_cache_dir`, as Terraform lays it out
  (`<host>/<namespace>/<type>/<version>/<os>_<arch>/`), is run from there:
  a restart needs no network.
- Another is downloaded from the
  [network mirror](https://developer.hashicorp.com/terraform/internals/provider-network-mirror-protocol),
  with the token of its host, and checked against the hashes the mirror
  gives (`zh:` of the zip or `h1:` of its contents, one is enough; a mirror
  that gives none is trusted over HTTPS, as by `terraform init`). It is
  unpacked aside, and moved into the cache once checked.
- `gen` installs it too: a `gen` before a deployment leaves the version
  ready for the service.
- A `network_mirror` is the only installation method; `direct` and
  `filesystem_mirror` are refused. `TF_PLUGIN_CACHE_DIR` overrides
  `plugin_cache_dir`. Former versions stay in the cache.

```bash
systemctl enable --now mergen@foreman
```
