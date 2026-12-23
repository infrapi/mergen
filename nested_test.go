package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	infraerrors "github.com/infrapi/kut/pkg/errors"
	"github.com/infrapi/kut/pkg/tofu"
)

// alertmanager looks like mimir_alertmanager_config: blocks of one object
// (global, route, http_config), repeated ones (receiver, webhook_configs),
// a map of objects (matchers) and a nested attribute (settings).
var alertmanager = tofu.Block{
	Attributes: map[string]tofu.Attribute{
		"id":        {Usage: tofu.UsageOptionalComputed, Type: cty.String},
		"templates": {Usage: tofu.UsageOptional, Type: cty.List(cty.String)},
		"settings": {Usage: tofu.UsageOptional, Nested: &tofu.NestedBlock{
			Nesting: tofu.NestingSingle,
			Block: tofu.Block{Attributes: map[string]tofu.Attribute{
				"region": {Usage: tofu.UsageOptional, Type: cty.String},
			}},
		}},
	},
	Blocks: map[string]tofu.NestedBlock{
		"global": {Nesting: tofu.NestingList, MaxItems: 1, Block: tofu.Block{
			Attributes: map[string]tofu.Attribute{
				"smtp_smarthost":     {Usage: tofu.UsageOptional, Type: cty.String},
				"smtp_from":          {Usage: tofu.UsageOptional, Type: cty.String},
				"smtp_auth_password": {Usage: tofu.UsageOptional, Type: cty.String, Sensitive: true},
			},
			Blocks: map[string]tofu.NestedBlock{
				"smtp_tls_config": {Nesting: tofu.NestingList, MaxItems: 1, Block: tofu.Block{Attributes: map[string]tofu.Attribute{
					"insecure_skip_verify": {Usage: tofu.UsageOptional, Type: cty.Bool},
				}}},
			},
		}},
		"route": {Nesting: tofu.NestingList, MinItems: 1, MaxItems: 1, Block: tofu.Block{Attributes: map[string]tofu.Attribute{
			"receiver":   {Usage: tofu.UsageRequired, Type: cty.String},
			"group_wait": {Usage: tofu.UsageRequired, Type: cty.String},
			"group_by":   {Usage: tofu.UsageOptional, Type: cty.List(cty.String)},
		}}},
		"receiver": {Nesting: tofu.NestingList, MinItems: 1, Block: tofu.Block{
			Attributes: map[string]tofu.Attribute{
				"name": {Usage: tofu.UsageRequired, Type: cty.String},
			},
			Blocks: map[string]tofu.NestedBlock{
				"webhook_configs": {Nesting: tofu.NestingList, Block: tofu.Block{
					Attributes: map[string]tofu.Attribute{
						"url":        {Usage: tofu.UsageRequired, Type: cty.String},
						"max_alerts": {Usage: tofu.UsageOptional, Type: cty.Number},
					},
					Blocks: map[string]tofu.NestedBlock{
						"http_config": {Nesting: tofu.NestingList, MaxItems: 1, Block: tofu.Block{Attributes: map[string]tofu.Attribute{
							"proxy_url": {Usage: tofu.UsageOptional, Type: cty.String},
							"token_wo":  {Usage: tofu.UsageOptional, Type: cty.String, WriteOnly: true},
						}}},
					},
				}},
			},
		}},
		// An optional block of one object that requires source, and a
		// required block of one object in it.
		"inhibit": {Nesting: tofu.NestingList, MaxItems: 1, Block: tofu.Block{
			Attributes: map[string]tofu.Attribute{
				"source": {Usage: tofu.UsageRequired, Type: cty.String},
				"equal":  {Usage: tofu.UsageOptional, Type: cty.String},
			},
			Blocks: map[string]tofu.NestedBlock{
				"target": {Nesting: tofu.NestingList, MinItems: 1, MaxItems: 1, Block: tofu.Block{Attributes: map[string]tofu.Attribute{
					"match": {Usage: tofu.UsageRequired, Type: cty.String},
					"regex": {Usage: tofu.UsageOptional, Type: cty.String},
				}}},
			},
		}},
		"matchers": {Nesting: tofu.NestingMap, Block: tofu.Block{Attributes: map[string]tofu.Attribute{
			"value": {Usage: tofu.UsageOptional, Type: cty.String},
		}}},
	},
}

const nestedRules = `
resources:
  grafana_folder:
    attributes:
      global.smtp_smarthost:
        value: '"smtp.example.com:587"'
      global.smtp_auth_password:
        hidden: true
      global.smtp_tls_config.insecure_skip_verify:
        value: 'false'
      route.group_wait:
        default: '"30s"'
      receiver.webhook_configs.url:
        pattern: '^https://[a-z0-9.-]+\.example\.com/'
      receiver.webhook_configs.http_config.proxy_url:
        default: '"http://proxy-" + ns + ".example.com:3128"'
      receiver.webhook_configs.max_alerts:
        ignore_drift: true
      matchers.value:
        default: '"none"'
      settings.region:
        default: '"emea"'
`

func nestedTestRules(t *testing.T) map[string]rule {
	t.Helper()
	rs, _, err := testParseRules(nestedRules, map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	return rs["grafana_folder"]
}

func TestParseNestedRules(t *testing.T) {
	rs := nestedTestRules(t)
	global := rs["global"]
	assert.Nil(t, global.Value, "a node only leads to its rules")
	require.NotNil(t, global.Nested["smtp_smarthost"].Value)
	require.NotNil(t, global.Nested["smtp_tls_config"].Nested["insecure_skip_verify"].Value)
	hook := rs["receiver"].Nested["webhook_configs"]
	assert.Equal(t, `^https://[a-z0-9.-]+\.example\.com/`, hook.Nested["url"].Pattern.String())
	assert.NotNil(t, hook.Nested["http_config"].Nested["proxy_url"].Default)
	assert.NotNil(t, rs["settings"].Nested["region"].Default)
}

func TestParseNestedRulesRejects(t *testing.T) {
	types := map[string]tofu.Block{"grafana_folder": alertmanager}
	attr := func(path, body string) string {
		return "resources:\n  grafana_folder:\n    attributes:\n      " + path + ":\n" + body
	}
	for name, c := range map[string]struct{ src, want string }{
		"unknown segment":      {attr("receiver.webhook_config.url", "        pattern: x\n"), `receiver has no block or attribute "webhook_config"`},
		"unknown top":          {attr("nope.url", "        pattern: x\n"), `has no attribute "nope"`},
		"under an attribute":   {attr("receiver.name.first", "        pattern: x\n"), "receiver.name is an attribute: nothing under it"},
		"a block":              {attr("receiver.webhook_configs", "        pattern: x\n"), "receiver.webhook_configs is a block: it takes a default, hidden or a description only"},
		"value under repeated": {attr("receiver.webhook_configs.url", "        value: '\"https://a.example.com/\"'\n"), "value fixes one attribute and decides the namespace: receiver is repeated"},
		"value under a map":    {attr("matchers.value", "        value: '\"x\"'\n"), "matchers is repeated"},
		"value creates":        {attr("inhibit.equal", "        value: '\"x\"'\n"), "a value creates inhibit when the request has none, but inhibit needs source"},
		"empty segment":        {attr("global..smtp_from", "        pattern: x\n"), `global has no block or attribute ""`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := testParseRules(c.src, types)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

// A value can create route when every required attribute of it has one.
func TestParseNestedRulesCreatable(t *testing.T) {
	src := "resources:\n  grafana_folder:\n    attributes:\n" +
		"      route.group_wait:\n        value: '\"30s\"'\n" +
		"      route.receiver:\n        default: ns\n"
	_, _, err := testParseRules(src, map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
}

// value and default give what the attribute takes, as the provider decodes
// its JSON.
func TestParseRulesTypes(t *testing.T) {
	types := map[string]tofu.Block{"grafana_folder": alertmanager}
	attr := func(path, body string) string {
		return "resources:\n  grafana_folder:\n    attributes:\n      " + path + ":\n" + body
	}
	for name, src := range map[string]string{
		"number to a string":         attr("global.smtp_from", "        default: '587'\n"),
		"bool to a string":           attr("global.smtp_from", "        default: 'true'\n"),
		"numeric string to a number": attr("receiver.webhook_configs.max_alerts", "        default: '\"5\"'\n"),
		"int expression to a number": attr("receiver.webhook_configs.max_alerts", "        default: 'ns.size()'\n"),
		"a list":                     attr("route.group_by", "        default: '[\"alertname\", ns]'\n"),
		"an object":                  attr("settings", "        default: '{\"region\": ns}'\n"),
		"spec, known at run time":    attr("global.smtp_from", "        default: 'spec.templates[0]'\n"),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := testParseRules(src, types)
			assert.NoError(t, err)
		})
	}
	for name, c := range map[string]struct{ src, want string }{
		"list to a string": {attr("global.smtp_from", "        default: '[\"a\"]'\n"), "which is no string"},
		"string to a bool": {attr("global.smtp_tls_config.insecure_skip_verify", "        value: ns\n"), "gives a string, the attribute is bool"},
		"text to a number": {attr("receiver.webhook_configs.max_alerts", "        default: '\"five\"'\n"), "which is no number"},
		"string to a list": {attr("route.group_by", "        default: ns\n"), "gives a string, the attribute is list of string"},
		"map to a list":    {attr("route.group_by", "        default: '{\"a\": ns}'\n"), "the attribute is list of string"},
		"unknown key":      {attr("settings", "        default: '{\"nope\": \"x\"}'\n"), "which is no object"},
		"constant breaks pattern": {
			attr("global.smtp_from", "        default: '\"root\"'\n        pattern: '@example\\.com$'\n"), "does not match",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := testParseRules(c.src, types)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

func TestSpecSchemaNested(t *testing.T) {
	s := specSchema(alertmanager, nestedTestRules(t), true)
	props := func(o object, path ...string) object {
		for _, p := range path {
			o = o["properties"].(object)[p].(object)
			if items, ok := o["items"].(object); ok {
				o = items
			}
		}
		return o
	}
	global := props(s, "global")
	assert.NotContains(t, global["properties"], "smtp_smarthost", "a value leaves the request")
	assert.NotContains(t, global["properties"], "smtp_auth_password", "hidden")
	assert.NotContains(t, props(global, "smtp_tls_config")["properties"], "insecure_skip_verify")
	route := props(s, "route")
	assert.Equal(t, []string{"receiver"}, route["required"], "a default makes group_wait optional")
	url := props(s, "receiver", "webhook_configs", "url")
	assert.Equal(t, `^https://[a-z0-9.-]+\.example\.com/`, url["pattern"])
	assert.Contains(t, props(s, "receiver", "webhook_configs", "http_config", "proxy_url"), "x-default")
	assert.Contains(t, props(s, "settings", "region"), "x-default")

	state := stateSchema(alertmanager, nestedTestRules(t))
	assert.NotContains(t, props(state, "global")["properties"], "smtp_auth_password")
	assert.Contains(t, props(state, "global")["properties"], "smtp_smarthost", "a value is in the state")
}

func TestApplyNestedRules(t *testing.T) {
	rs := nestedTestRules(t)
	spec := map[string]any{
		"route": []any{map[string]any{"receiver": "ops"}},
		"receiver": []any{
			map[string]any{"name": "ops", "webhook_configs": []any{
				map[string]any{"url": "https://a.example.com/"},
				map[string]any{"url": "https://b.example.com/", "http_config": []any{map[string]any{}}},
			}},
			map[string]any{"name": "dev"},
		},
		"matchers": map[string]any{"env": map[string]any{}, "team": map[string]any{"value": "sre"}},
	}
	got, err := applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", spec, nil)
	require.NoError(t, err)

	assert.Equal(t, []any{map[string]any{
		"smtp_smarthost":  "smtp.example.com:587",
		"smtp_tls_config": []any{map[string]any{"insecure_skip_verify": false}},
	}}, got["global"], "a value creates the blocks of one object on its way")
	assert.Equal(t, []any{map[string]any{"receiver": "ops", "group_wait": "30s"}}, got["route"])
	hooks := got["receiver"].([]any)[0].(map[string]any)["webhook_configs"].([]any)
	assert.NotContains(t, hooks[0], "http_config", "a default creates no object")
	assert.Equal(t, []any{map[string]any{"proxy_url": "http://proxy-acme.example.com:3128"}}, hooks[1].(map[string]any)["http_config"])
	assert.NotContains(t, got["receiver"].([]any)[1], "webhook_configs")
	assert.Equal(t, map[string]any{"env": map[string]any{"value": "none"}, "team": map[string]any{"value": "sre"}}, got["matchers"])
	assert.NotContains(t, got, "settings", "a default creates no object")
	assert.NotContains(t, spec, "global", "the request is not changed")

	// On an update, a block of one object keeps its current value.
	prior := map[string]any{"route": []any{map[string]any{"receiver": "ops", "group_wait": "1m"}}}
	got, err = applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", spec, prior)
	require.NoError(t, err)
	assert.Equal(t, "1m", got["route"].([]any)[0].(map[string]any)["group_wait"])
}

func TestVisibleNested(t *testing.T) {
	state := map[string]any{
		"global": []any{map[string]any{"smtp_from": "a@example.com", "smtp_auth_password": "secret"}},
		"receiver": []any{map[string]any{"name": "ops", "webhook_configs": []any{
			map[string]any{"url": "https://a.example.com/", "http_config": []any{map[string]any{"proxy_url": "p", "token_wo": nil}}},
		}}},
	}
	got := visible(alertmanager, nestedTestRules(t), state)
	assert.Equal(t, []any{map[string]any{"smtp_from": "a@example.com"}}, got["global"])
	http := got["receiver"].([]any)[0].(map[string]any)["webhook_configs"].([]any)[0].(map[string]any)["http_config"]
	assert.Equal(t, []any{map[string]any{"proxy_url": "p"}}, http, "write-only and hidden attributes leave nested blocks too")
}

func TestOwnsNested(t *testing.T) {
	rs := nestedTestRules(t)
	own := func(state map[string]any) bool {
		ok, err := ownsBlock(alertmanager, rs, "mimir_alertmanager_config", "", "acme", state)
		require.NoError(t, err)
		return ok
	}
	ours := map[string]any{"global": []any{map[string]any{
		"smtp_smarthost":  "smtp.example.com:587",
		"smtp_tls_config": []any{map[string]any{"insecure_skip_verify": false}},
	}}}
	assert.True(t, own(ours))
	assert.False(t, own(map[string]any{"global": []any{map[string]any{"smtp_smarthost": "smtp.other.com:25"}}}))
	assert.False(t, own(map[string]any{}), "the state must hold the blocks a value is in")
}

func TestShownChange(t *testing.T) {
	rs := nestedTestRules(t)
	for path, want := range map[string]bool{
		"route[0].group_wait":                                    true,
		"global[0].smtp_auth_password":                           false,
		"receiver[0].webhook_configs[1].max_alerts":              false,
		"receiver[0].webhook_configs[1].url":                     true,
		"receiver[0].webhook_configs[0].http_config[0].token_wo": false,
		`matchers["a.b"].value`:                                  true,
		"templates[0]":                                           true,
		"unknown":                                                true,
	} {
		assert.Equal(t, want, shownChange(alertmanager, rs, path), path)
	}
}

func TestPathNames(t *testing.T) {
	assert.Equal(t, []string{"receiver", "webhook_configs", "url"}, pathNames("receiver[0].webhook_configs[12].url"))
	assert.Equal(t, []string{"labels", "x"}, pathNames(`labels["a.b]\"c"].x`))
	assert.Equal(t, []string{"title"}, pathNames("title"))
}

func TestRuledPaths(t *testing.T) {
	fixed, drift := ruledPaths(nestedTestRules(t), "")
	assert.Equal(t, []string{"global.smtp_smarthost", "global.smtp_tls_config.insecure_skip_verify"}, fixed)
	assert.Equal(t, []string{"receiver.webhook_configs.max_alerts"}, drift)
}

func TestExampleNested(t *testing.T) {
	ex := example(alertmanager, nestedTestRules(t), true)
	assert.Equal(t, []any{map[string]any{"receiver": "example"}}, ex["route"], "group_wait has a default")
}

func TestDataRulesNoPath(t *testing.T) {
	f, err := parseTestConfig("data_sources:\n  grafana_folder:\n    attributes:\n      global.smtp_from:\n        default: '\"a\"'\n")
	require.NoError(t, err)
	_, err = parseDataRules(f, "grafana.yaml", map[string]tofu.Block{"grafana_folder": alertmanager})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no dotted path")
}

// A whole block takes a default, which gives it when the request has none,
// or hidden, which leaves it out of the request and the answer.
const blockRules = `
resources:
  grafana_folder:
    attributes:
      route:
        default: '[{"receiver": ns}]'
      route.group_wait:
        default: '"30s"'
      global:
        hidden: true
        default: '[{"smtp_smarthost": "smtp.example.com:587"}]'
      global.smtp_tls_config.insecure_skip_verify:
        value: 'false'
      receiver.webhook_configs.http_config:
        hidden: true
`

func blockTestRules(t *testing.T) map[string]rule {
	t.Helper()
	rs, _, err := testParseRules(blockRules, map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	return rs["grafana_folder"]
}

func TestParseBlockRules(t *testing.T) {
	rs := blockTestRules(t)
	assert.NotNil(t, rs["route"].Default)
	assert.NotNil(t, rs["route"].Nested["group_wait"].Default)
	assert.True(t, rs["global"].Hidden)

	types := map[string]tofu.Block{"grafana_folder": alertmanager}
	attr := func(path, body string) string {
		return "resources:\n  grafana_folder:\n    attributes:\n      " + path + ":\n" + body
	}
	for name, c := range map[string]struct{ src, want string }{
		"required attribute missing": {attr("route", "        default: '[{\"receiver\": \"ops\"}]'\n"), "route: default: gives no group_wait, which route needs"},
		"nested required missing": {
			attr("receiver", "        default: '[{\"name\": \"ops\", \"webhook_configs\": [{}]}]'\n"),
			"gives no url, which receiver.webhook_configs needs",
		},
		"an object for a list":    {attr("global", "        default: '{\"smtp_from\": \"a\"}'\n"), "which is no list of object"},
		"unknown key":             {attr("global", "        default: '[{\"nope\": \"a\"}]'\n"), "which is no list of object"},
		"a value":                 {attr("global", "        value: '[{}]'\n"), "global is a block: it takes a default, hidden or a description only"},
		"ignore_drift on a block": {attr("global", "        ignore_drift: true\n"), "global is a block"},
		"value on a nested attribute": {
			attr("settings", "        value: '{\"region\": ns}'\n"),
			"settings is a nested attribute: it takes a default, hidden, ignore_drift or a description only",
		},
		"pattern on a nested attribute": {attr("settings", "        pattern: x\n"), "settings is a nested attribute"},
		"hidden required":               {attr("route", "        hidden: true\n"), "hidden only with a value or a default"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := testParseRules(c.src, types)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

func TestApplyBlockDefault(t *testing.T) {
	rs := blockTestRules(t)
	got, err := applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", map[string]any{"route": []any{}}, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"receiver": "acme", "group_wait": "30s"}}, got["route"],
		"an empty list is no block: the default gives it, the rules under it apply")
	assert.Equal(t, []any{map[string]any{
		"smtp_smarthost":  "smtp.example.com:587",
		"smtp_tls_config": []any{map[string]any{"insecure_skip_verify": false}},
	}}, got["global"])

	own := []any{map[string]any{"receiver": "ops", "group_wait": "1m"}}
	got, err = applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", map[string]any{"route": own}, nil)
	require.NoError(t, err)
	assert.Equal(t, own, got["route"], "the request's block wins whole")

	prior := map[string]any{"route": []any{map[string]any{"receiver": "old", "group_wait": "5m"}}}
	got, err = applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", map[string]any{}, prior)
	require.NoError(t, err)
	assert.Equal(t, prior["route"], got["route"], "on an update, the current block wins")
}

func TestBlockRulesSchema(t *testing.T) {
	rs := blockTestRules(t)
	spec := specSchema(alertmanager, rs, true)
	props := spec["properties"].(object)
	assert.NotContains(t, spec["required"], "route", "a default makes a required block optional")
	assert.Contains(t, props["route"], "x-default")
	assert.NotContains(t, props, "global", "a hidden block leaves the request")
	hook := props["receiver"].(object)["items"].(object)["properties"].(object)["webhook_configs"].(object)["items"].(object)
	assert.NotContains(t, hook["properties"], "http_config")

	state := stateSchema(alertmanager, rs)["properties"].(object)
	assert.NotContains(t, state, "global", "and the answer")
	assert.Contains(t, state, "route")

	got := visible(alertmanager, rs, map[string]any{"global": []any{map[string]any{"smtp_from": "a"}}, "route": []any{}})
	assert.NotContains(t, got, "global")
	assert.False(t, shownChange(alertmanager, rs, "global[0].smtp_from"))
	assert.False(t, shownChange(alertmanager, rs, "receiver[0].webhook_configs[0].http_config[0].proxy_url"))
	assert.True(t, shownChange(alertmanager, rs, "route[0].receiver"))

	fixed, _ := ruledPaths(rs, "")
	assert.Empty(t, fixed, "nothing under a hidden block is listed")
	assert.NotContains(t, example(alertmanager, rs, true), "route")
}

// A nested attribute takes hidden and default together, as a block does.
func TestHiddenDefaultNestedAttribute(t *testing.T) {
	src := "resources:\n  grafana_folder:\n    attributes:\n" +
		"      settings:\n        hidden: true\n        default: '{\"region\": \"emea-\" + ns}'\n"
	all, _, err := testParseRules(src, map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	rs := all["grafana_folder"]

	assert.NotContains(t, specSchema(alertmanager, rs, true)["properties"], "settings", "no caller sets it")
	assert.NotContains(t, stateSchema(alertmanager, rs)["properties"], "settings", "no answer shows it")
	got, err := applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", map[string]any{}, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"region": "emea-acme"}, got["settings"], "the provider gets it")
	assert.NotContains(t, visible(alertmanager, rs, map[string]any{"settings": got["settings"]}), "settings")
	assert.False(t, shownChange(alertmanager, rs, "settings.region"))

	_, _, err = testParseRules("resources:\n  grafana_folder:\n    attributes:\n"+
		"      settings:\n        hidden: true\n        default: '{\"zone\": \"a\"}'\n",
		map[string]tofu.Block{"grafana_folder": alertmanager})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "which is no object")
}

// A default that reads ns is checked at start for a sample namespace; one
// that reads the request, when a request gives it.
func TestBlockDefaultReadingVariables(t *testing.T) {
	types := map[string]tofu.Block{"grafana_folder": alertmanager}
	_, _, err := testParseRules("resources:\n  grafana_folder:\n    attributes:\n"+
		"      route:\n        hidden: true\n        default: '[{\"receiver\": ns}]'\n", types)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "route: default: gives no group_wait, which route needs")

	all, _, err := testParseRules("resources:\n  grafana_folder:\n    attributes:\n"+
		"      route:\n        default: '[{\"receiver\": spec.templates[0]}]'\n", types)
	require.NoError(t, err, "what reads spec is known per request")
	_, err = applyRules(alertmanager, all["grafana_folder"], "mimir_alertmanager_config", "acme",
		map[string]any{"templates": []any{"ops"}}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "route: the default")
	assert.Contains(t, err.Error(), "gives no group_wait, which route needs")
	assert.Equal(t, 500, infraerrors.ErrorCode(err), "the API's configuration, not the caller's request")
}

// A required block of one object whose rules give all it requires may be
// left out: it is created, the rules filling it.
func TestRequiredBlockFilled(t *testing.T) {
	src := "resources:\n  grafana_folder:\n    attributes:\n" +
		"      route.receiver:\n        default: '\"probe-\" + ns'\n" +
		"      route.group_wait:\n        default: '\"30s\"'\n"
	all, _, err := testParseRules(src, map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	rs := all["grafana_folder"]

	assert.NotContains(t, specSchema(alertmanager, rs, true)["required"], "route")
	assert.NotContains(t, example(alertmanager, rs, true), "route")
	got, err := applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme", map[string]any{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"receiver": "probe-acme", "group_wait": "30s"}}, got["route"])

	got, err = applyRules(alertmanager, rs, "mimir_alertmanager_config", "acme",
		map[string]any{"route": []any{map[string]any{"receiver": "ops", "group_by": []any{"a"}}}}, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"receiver": "ops", "group_by": []any{"a"}, "group_wait": "30s"}}, got["route"],
		"a block the request gives is filled as before")

	// One required attribute left without a rule: the block stays required.
	half, _, err := testParseRules("resources:\n  grafana_folder:\n    attributes:\n"+
		"      route.receiver:\n        default: ns\n", map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	assert.Contains(t, specSchema(alertmanager, half["grafana_folder"], true)["required"], "route")

	// A list that needs one object at least gets one.
	many, _, err := testParseRules("resources:\n  grafana_folder:\n    attributes:\n"+
		"      receiver.name:\n        default: ns\n", map[string]tofu.Block{"grafana_folder": alertmanager})
	require.NoError(t, err)
	got, err = applyRules(alertmanager, many["grafana_folder"], "mimir_alertmanager_config", "acme", map[string]any{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"name": "acme"}}, got["receiver"])
}

// A value under a block the contract requires creates nothing: the request
// gives the block. Under an optional block, what Mergen may create must
// have all it requires, blocks it requires included.
func TestCreatableRequiredBlocks(t *testing.T) {
	types := map[string]tofu.Block{"grafana_folder": alertmanager}
	rules := func(lines ...string) string {
		src := "resources:\n  grafana_folder:\n    attributes:\n"
		for _, l := range lines {
			src += "      " + l + "\n"
		}
		return src
	}
	_, _, err := testParseRules(rules("route.group_wait: {value: '\"30s\"'}"), types)
	require.NoError(t, err, "route is in every request, with its receiver")

	_, _, err = testParseRules(rules("inhibit.source: {value: ns}"), types)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a value creates inhibit when the request has none, but inhibit needs the block target")

	_, _, err = testParseRules(rules("inhibit.source: {value: ns}", "inhibit.target.regex: {value: '\"x\"'}"), types)
	require.Error(t, err, "target is required, but in an inhibit Mergen may create")
	assert.Contains(t, err.Error(), "a value creates inhibit.target when the request has none, but inhibit.target needs match")

	all, _, err := testParseRules(rules("inhibit.source: {value: ns}", "inhibit.target.match: {value: '\"alertname\"'}"), types)
	require.NoError(t, err)
	got, err := applyRules(alertmanager, all["grafana_folder"], "mimir_alertmanager_config", "acme", map[string]any{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"source": "acme", "target": []any{map[string]any{"match": "alertname"}}}}, got["inhibit"])
}
