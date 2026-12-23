package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	infraerrors "github.com/infrapi/kut/pkg/errors"
	"github.com/infrapi/kut/pkg/logger"
	"github.com/infrapi/kut/pkg/server"
	"github.com/infrapi/kut/pkg/tofu"
)

// provider is what the handlers need from a running provider; *tofu.Provider
// has it.
type provider interface {
	Create(ctx context.Context, resourceType string, config map[string]any) (tofu.Resource, error)
	Import(ctx context.Context, resourceType, id string) (tofu.Resource, error)
	Update(ctx context.Context, state tofu.Resource, config map[string]any) (tofu.Resource, error)
	Delete(ctx context.Context, state tofu.Resource) error
	ReadDataSource(ctx context.Context, dataSource string, config map[string]any) (map[string]any, error)
	Plan(ctx context.Context, state tofu.Resource, config map[string]any) (tofu.ResourcePlan, error)
}

// handlers serve every resource and data source of the API, each with its
// provider, and keep nothing: the caller keeps the id Create returns, and
// every other call rebuilds the resource's state from it by importing it
// from the provider.
type handlers struct {
	api *api
	// providers are the API's providers, by name.
	providers map[string]providerSet
	// access, when set, checks every request against the RBAC.
	access *access
}

// providerSet is a provider of the API: its processes, and how long a change
// it makes may take, which outlives its request.
type providerSet struct {
	providers
	timeout time.Duration
}

func newHandlers(a *api, ps map[string]providerSet) *handlers {
	return &handlers{api: a, providers: ps}
}

func (h *handlers) routes(r gin.IRouter) {
	for t := range h.api.types {
		base := strings.NewReplacer("{namespace}", ":namespace").Replace(h.api.base(t))
		var guard []gin.HandlerFunc
		if h.access != nil {
			guard = []gin.HandlerFunc{h.authorize(h.api.segment(t))}
		}
		r.POST(base, append(guard, h.create(t))...)
		r.GET(base+"/:id", append(guard, h.get(t))...)
		r.PUT(base+"/:id", append(guard, h.update(t))...)
		r.DELETE(base+"/:id", append(guard, h.delete(t))...)
	}
	for ds := range h.api.dataSources {
		base := strings.NewReplacer("{namespace}", ":namespace").Replace(h.api.dataBase(ds))
		var guard []gin.HandlerFunc
		if h.access != nil {
			guard = []gin.HandlerFunc{h.authorize(h.api.dataSegment(ds))}
		}
		r.GET(base, append(guard, h.read(ds))...)
	}
}

func (h *handlers) create(t string) gin.HandlerFunc {
	return func(c *gin.Context) {
		spec, ok := decodeSpec(c)
		if !ok {
			return
		}
		config, err := h.config(t, c.Param("namespace"), spec, nil)
		if err != nil {
			server.AbortError(c, err)
			return
		}
		p, release, ok := h.acquire(c, h.api.served[t].provider)
		if !ok {
			return
		}
		defer release()
		if dryRun(c) {
			h.plan(c, p, t, nil, config)
			return
		}
		ctx, cancel := h.change(c, h.api.served[t].provider)
		defer cancel()
		res, err := p.Create(ctx, h.api.served[t].typ, config)
		if err != nil {
			h.fail(c, h.api.served[t].provider, err)
			return
		}
		if err := h.kept(ctx, p, t, c.Param("namespace"), res); err != nil {
			server.AbortError(c, err)
			return
		}
		// No one will get the id: the resource would be no one's.
		if c.Request.Context().Err() != nil {
			server.AbortError(c, h.undo(ctx, p, t, res, "the caller left before the "+t+" was created"))
			return
		}
		c.JSON(http.StatusCreated, h.view(t, res))
	}
}

func (h *handlers) get(t string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, release, ok := h.acquire(c, h.api.served[t].provider)
		if !ok {
			return
		}
		defer release()
		res, ok := h.current(c, p, t)
		if !ok {
			return
		}
		c.JSON(http.StatusOK, h.view(t, res))
	}
}

func (h *handlers) update(t string) gin.HandlerFunc {
	return func(c *gin.Context) {
		spec, ok := decodeSpec(c)
		if !ok {
			return
		}
		p, release, ok := h.acquire(c, h.api.served[t].provider)
		if !ok {
			return
		}
		defer release()
		prior, ok := h.current(c, p, t)
		if !ok {
			return
		}
		config, err := h.config(t, c.Param("namespace"), spec, prior.Attributes)
		if err != nil {
			server.AbortError(c, err)
			return
		}
		if dryRun(c) {
			h.plan(c, p, t, &prior, config)
			return
		}
		ctx, cancel := h.change(c, h.api.served[t].provider)
		defer cancel()
		res, err := p.Update(ctx, prior, config)
		if err != nil {
			h.fail(c, h.api.served[t].provider, err)
			return
		}
		c.JSON(http.StatusOK, h.view(t, res))
	}
}

func (h *handlers) delete(t string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, release, ok := h.acquire(c, h.api.served[t].provider)
		if !ok {
			return
		}
		defer release()
		prior, ok := h.current(c, p, t)
		if !ok {
			return
		}
		ctx, cancel := h.change(c, h.api.served[t].provider)
		defer cancel()
		if err := p.Delete(ctx, prior); err != nil {
			h.fail(c, h.api.served[t].provider, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// acquire takes a slot at the process of provider for the path's namespace,
// waiting while all are taken. It answers and returns false when it cannot,
// such as when the caller leaves first: nothing was done.
func (h *handlers) acquire(c *gin.Context, provider string) (p provider, release func(), ok bool) {
	p, release, err := h.providers[provider].acquire(c.Request.Context(), c.Param("namespace"))
	if err != nil {
		server.AbortError(c, err)
		return nil, nil, false
	}
	return p, release, true
}

// change is the context of a change to the provider. It is not cancelled
// when the caller leaves: a change cut short may or may not have been made,
// and no one would know which.
func (h *handlers) change(c *gin.Context, provider string) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(c.Request.Context()), h.providers[provider].timeout)
}

// current rebuilds the state of the resource the path names from its id
// alone, as `terraform import` does (an id the provider cannot find is a
// 404), then checks it belongs to the namespace: an id is the caller's to send,
// and could name another namespace's resource.
func (h *handlers) current(c *gin.Context, p provider, t string) (tofu.Resource, bool) {
	id := c.Param("id")
	res, err := p.Import(c.Request.Context(), h.api.served[t].typ, id)
	if err != nil {
		h.fail(c, h.api.served[t].provider, err)
		return tofu.Resource{}, false
	}
	owns, err := h.owns(t, c.Param("namespace"), res.Attributes)
	if err != nil {
		server.AbortError(c, err)
		return tofu.Resource{}, false
	}
	if !owns {
		server.AbortError(c, infraerrors.NotFound("%s %q not found", t, id))
		return tofu.Resource{}, false
	}
	return res, true
}

// kept makes sure a resource just created holds what the rules fixed: a
// provider may store another value than the one it was given without an
// error, such as the default org for an org id it cannot parse. The
// resource is then out of the namespace's reach, possibly in another namespace's:
// it is deleted.
func (h *handlers) kept(ctx context.Context, p provider, t, namespace string, res tofu.Resource) error {
	owns, err := h.owns(t, namespace, res.Attributes)
	if err != nil || owns {
		return err
	}
	return h.undo(ctx, p, t, res, fmt.Sprintf("the provider stored the %s with other values than the rules fix for namespace %q", t, namespace))
}

// undo deletes a resource just created that must not stay, and returns the
// error that says why, and whether it is gone.
func (h *handlers) undo(ctx context.Context, p provider, t string, res tofu.Resource, why string) error {
	id := fmt.Sprint(res.Attributes["id"])
	if err := p.Delete(ctx, res); err != nil {
		logger.L().Error("left a resource behind", logger.String("type", t), logger.String("id", id), logger.String("why", why), logger.Err(err))
		return infraerrors.Upstream(false, "%s; deleting %s %q failed: %v", why, t, id, err)
	}
	logger.L().Warn("deleted a resource just created", logger.String("type", t), logger.String("id", id), logger.String("why", why))
	return infraerrors.Upstream(false, "%s; it was deleted", why)
}

// owns reports whether every attribute a rule fixes has, in state, the
// value the rule gives for this namespace.
func (h *handlers) owns(t, namespace string, state map[string]any) (bool, error) {
	return ownsBlock(h.api.types[t], h.api.rules[t], t, "", namespace, state)
}

// ownsBlock is owns for state, an object of block b, prefix its path; a
// value under a block is under blocks of one object each, which the state
// must hold.
func ownsBlock(b tofu.Block, rs map[string]rule, t, prefix, namespace string, state map[string]any) (bool, error) {
	for name, r := range rs {
		if r.Value != nil {
			want, err := r.Value.eval(namespace, nil)
			if err != nil {
				return false, fmt.Errorf("%s.%s: value: %w", t, joinPath(prefix, name), err)
			}
			// Compared as text: a rule may give a number to a string attribute.
			if fmt.Sprint(state[name]) != fmt.Sprint(want) {
				return false, nil
			}
		}
		if !hasValue(r.Nested) {
			continue
		}
		nb, ok := nestedOf(b, name)
		if !ok {
			continue
		}
		el := uniqueElement(nb, state[name])
		if el == nil {
			return false, nil
		}
		if owns, err := ownsBlock(nb.Block, r.Nested, t, joinPath(prefix, name), namespace, el); err != nil || !owns {
			return owns, err
		}
	}
	return true, nil
}

// uniqueElement is the object a block of one object holds in v, nil if
// none.
func uniqueElement(nb tofu.NestedBlock, v any) map[string]any {
	switch v := v.(type) {
	case map[string]any:
		if nb.Nesting == tofu.NestingSingle || nb.Nesting == tofu.NestingGroup {
			return v
		}
	case []any:
		if len(v) > 0 {
			m, _ := v[0].(map[string]any)
			return m
		}
	}
	return nil
}

// fail answers with a provider's error. pkg/tofu classifies what it can: a
// configuration the provider refuses is a 422, a change that needs replacing
// the resource a 409, an unknown id a 404. The rest is a 502, which the
// first error rule matching the provider's text turns into the HTTP error it
// stands for, provider's rules first, then the top-level ones; one no rule
// matches stays a 502 upstream_error.
func (h *handlers) fail(c *gin.Context, provider string, err error) {
	var e *infraerrors.Error
	if !infraerrors.As(err, &e) || e.Code != http.StatusBadGateway || (e.Slug != "" && e.Slug != upstreamError) {
		server.AbortError(c, err)
		return
	}
	// The cause holds what the provider's process said when it failed to
	// answer at all, such as a refused connection.
	text := e.Message + " " + e.Solution
	if e.Err != nil {
		text += " " + e.Err.Error()
	}
	for _, r := range h.api.errors[provider] {
		if r.Match.MatchString(text) {
			mapped := &infraerrors.Error{
				Code: r.Status, Slug: r.Slug, Title: r.Title, Message: e.Message,
				Solution: e.Solution, Origin: e.Origin, Err: err,
			}
			server.AbortError(c, mapped.WithRetryable(r.Retryable))
			return
		}
	}
	if e.Slug == upstreamError {
		server.AbortError(c, err)
		return
	}
	mapped := infraerrors.Upstream(false, "%s", e.Message)
	mapped.Solution, mapped.Origin, mapped.Err = e.Solution, e.Origin, err
	server.AbortError(c, mapped)
}

// upstreamError is the code pkg/tofu gives a provider's failure it cannot
// classify, as infraerrors.Upstream does.
const upstreamError = "upstream_error"

func decodeSpec(c *gin.Context) (map[string]any, bool) {
	var spec map[string]any
	if err := json.NewDecoder(c.Request.Body).Decode(&spec); err != nil {
		server.AbortError(c, infraerrors.Invalid("body: %v", err))
		return nil, false
	}
	return spec, true
}

// config is what the provider gets: the caller's spec, with the rules of
// the resource type applied. A default fills an attribute the spec lacks; on
// an update, the current value wins over the default, so that renaming a
// folder does not change the uid derived from its first name.
func (h *handlers) config(t, namespace string, spec, prior map[string]any) (map[string]any, error) {
	return applyRules(h.api.types[t], h.api.rules[t], t, namespace, spec, prior)
}

// applyRules is config, for the rules rs of t, a resource type's or a data
// source's, whose block is b.
func applyRules(b tofu.Block, rs map[string]rule, t, namespace string, spec, prior map[string]any) (map[string]any, error) {
	return applyBlock(b, rs, t, "", namespace, spec, spec, prior)
}

// applyBlock is obj, an object of block b in the request at path prefix,
// with the rules rs applied; prior is the same object in the current
// resource. Expressions read spec, the whole request.
func applyBlock(b tofu.Block, rs map[string]rule, t, prefix, namespace string, spec, obj, prior map[string]any) (map[string]any, error) {
	config := maps.Clone(obj)
	if config == nil {
		config = map[string]any{}
	}
	for name, r := range rs {
		path := joinPath(prefix, name)
		defaulted := false
		switch {
		case r.Value != nil:
			v, err := r.Value.eval(namespace, spec)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: value: %w", t, path, err)
			}
			config[name] = v
		case r.Default != nil && absent(config[name]):
			if v, ok := prior[name]; ok && !absent(v) && v != "" {
				config[name] = v
				break
			}
			v, err := r.Default.eval(namespace, spec)
			if err != nil {
				return nil, infraerrors.Invalid("%s: no value, and the default %s cannot be computed: %v", path, r.Default.source, err)
			}
			if err := r.check(v); err != nil {
				return nil, infraerrors.Invalid("%s: derived from %s: %v", path, r.Default.source, err)
			}
			config[name] = v
			defaulted = true
		}
		nb, ok := nestedOf(b, name)
		if !ok || (len(r.Nested) == 0 && !defaulted) {
			continue
		}
		if len(r.Nested) > 0 {
			// A required block the rules fill: created when the request has none.
			create := !required(b, name, r) && mandatory(b, name)
			v, err := applyNested(nb, r.Nested, create, t, path, namespace, spec, config[name], prior[name])
			if err != nil {
				return nil, err
			}
			if v != nil {
				config[name] = v
			}
		}
		// A default the start could not evaluate: what it gave, with the
		// rules under it applied, must hold what the block requires.
		if defaulted {
			for _, el := range elements(nb, config[name]) {
				if err := holds(nb.Block, nil, el, path); err != nil {
					return nil, infraerrors.New(http.StatusInternalServerError, "rules", "%s.%s: the default %s %v: fix the API's configuration", t, path, r.Default.source, err)
				}
			}
		}
	}
	return config, nil
}

// applyNested applies the rules rs to each object of block nb in v: a
// default fills the objects there are; a value, under blocks of one object
// only, creates the object when there is none, or the state would not hold
// it; create makes one too, for a required block whose rules fill it.
// prior gives the current values of blocks of one object, and of a map's
// objects by key: a list's are not matched with the request's.
func applyNested(nb tofu.NestedBlock, rs map[string]rule, create bool, t, path, namespace string, spec map[string]any, v, prior any) (any, error) {
	switch nb.Nesting {
	case tofu.NestingSingle, tofu.NestingGroup:
		el, _ := v.(map[string]any)
		if el == nil && !hasValue(rs) && !create {
			return v, nil
		}
		p, _ := prior.(map[string]any)
		return applyBlock(nb.Block, rs, t, path, namespace, spec, el, p)
	case tofu.NestingList, tofu.NestingSet:
		list, _ := v.([]any)
		if len(list) == 0 {
			if !create && (!unique(nb) || !hasValue(rs)) {
				return v, nil
			}
			list = []any{map[string]any{}}
		}
		var pl []any
		if unique(nb) {
			pl, _ = prior.([]any)
		}
		out := make([]any, len(list))
		for i, e := range list {
			el, ok := e.(map[string]any)
			if !ok {
				out[i] = e // the contract has refused it already
				continue
			}
			var p map[string]any
			if i < len(pl) {
				p, _ = pl[i].(map[string]any)
			}
			applied, err := applyBlock(nb.Block, rs, t, fmt.Sprintf("%s[%d]", path, i), namespace, spec, el, p)
			if err != nil {
				return nil, err
			}
			out[i] = applied
		}
		return out, nil
	case tofu.NestingMap:
		m, _ := v.(map[string]any)
		if m == nil {
			return v, nil
		}
		pm, _ := prior.(map[string]any)
		out := make(map[string]any, len(m))
		for k, e := range m {
			el, ok := e.(map[string]any)
			if !ok {
				out[k] = e
				continue
			}
			p, _ := pm[k].(map[string]any)
			applied, err := applyBlock(nb.Block, rs, t, fmt.Sprintf("%s[%q]", path, k), namespace, spec, el, p)
			if err != nil {
				return nil, err
			}
			out[k] = applied
		}
		return out, nil
	}
	return v, nil
}

// view is a resource as the API returns it: the provider's state, id
// included, sensitive values too, without write-only nor hidden attributes.
func (h *handlers) view(t string, res tofu.Resource) map[string]any {
	return visible(h.api.types[t], h.api.rules[t], res.Attributes)
}

// visible is attrs without the write-only attributes of b, nor those rs
// hide, in nested blocks too.
func visible(b tofu.Block, rs map[string]rule, attrs map[string]any) map[string]any {
	state := make(map[string]any, len(attrs))
	for k, v := range attrs {
		if a, ok := b.Attributes[k]; (ok && a.WriteOnly) || rs[k].Hidden {
			continue
		}
		if nb, ok := nestedOf(b, k); ok {
			v = visibleNested(nb, rs[k].Nested, v)
		}
		state[k] = v
	}
	return state
}

// visibleNested is visible for each object of block nb in v.
func visibleNested(nb tofu.NestedBlock, rs map[string]rule, v any) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = e
			if m, ok := e.(map[string]any); ok {
				out[i] = visible(nb.Block, rs, m)
			}
		}
		return out
	case map[string]any:
		if nb.Nesting != tofu.NestingMap {
			return visible(nb.Block, rs, v)
		}
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = e
			if m, ok := e.(map[string]any); ok {
				out[k] = visible(nb.Block, rs, m)
			}
		}
		return out
	}
	return v
}
