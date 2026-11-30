# The mergen image GoReleaser publishes on every release
# (ghcr.io/infrapi/mergen, see .goreleaser.yaml): the mergen binary it
# has just built, for each platform, on Alpine. A container per provider, as
# a systemd instance per provider with the packages. Mount:
#
#   /etc/mergen/mergen.yaml   the provider's file (-config)
#   /etc/mergen/mergen.env    INFRAPI_APP_*, its listen address
#                             0.0.0.0:8080 to be reached from outside
#   /etc/mergen/terraformrc   with a network_mirror, to install providers
#                             by source; the image's has none
#   /var/lib/mergen           a volume: the installed providers, kept
#                             across restarts
#
#   podman run -v ./grafana.yaml:/etc/mergen/mergen.yaml:ro,z \
#     -v ./grafana.env:/etc/mergen/mergen.env:ro,z \
#     -v mergen-providers:/var/lib/mergen -p 8080:8080 ghcr.io/infrapi/mergen
#   podman run --rm ghcr.io/infrapi/mergen version
FROM docker.io/library/alpine:3.22

# ca-certificates: the providers' APIs, the mirror, Kayra and Vault over
# TLS. curl: the healthcheck an orchestrator runs.
RUN apk add --no-cache ca-certificates curl \
 && adduser -D -H -u 10001 mergen \
 && mkdir -p /etc/mergen /var/lib/mergen/providers \
 && printf 'plugin_cache_dir = "/var/lib/mergen/providers"\n' > /etc/mergen/terraformrc \
 && chown -R mergen /var/lib/mergen

ARG TARGETPLATFORM
COPY $TARGETPLATFORM/mergen /usr/local/bin/

ENV INFRAPI_CONFIG_DOTENV_FILE=/etc/mergen/mergen.env \
    TF_CLI_CONFIG_FILE=/etc/mergen/terraformrc
VOLUME /var/lib/mergen
USER mergen
EXPOSE 8080
ENTRYPOINT ["mergen"]
CMD ["serve", "-config", "/etc/mergen/mergen.yaml"]
