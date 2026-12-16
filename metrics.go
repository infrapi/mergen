package main

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The pool's metrics, on the default registry, which the server's
// <root>/-/metrics exposes, by provider (the providers entry's name). No
// namespace label: namespaces are unbounded, and GET <root>/-/providers
// lists them.
var (
	providersRunning = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mergen_providers",
		Help: "Provider processes running, one per provider and namespace with recent requests.",
	}, []string{"provider"})
	providerStarts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mergen_provider_starts_total",
		Help: "Provider processes started for a namespace, by provider and result: ok, or failed (an unknown namespace included).",
	}, []string{"provider", "result"})
	providerStops = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mergen_provider_stops_total",
		Help: "Provider processes stopped, by provider and reason: idle, max_age, evicted, gone or shutdown.",
	}, []string{"provider", "reason"})
)
