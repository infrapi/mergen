package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/infrapi/kut/pkg/tofu"
)

// ruleTarget is the attribute, or the block, a rule's dotted path names.
type ruleTarget struct {
	segs []string
	// attr is the attribute; for a block, an optional attribute holding it.
	attr tofu.Attribute
	// whole is "block" or "nested attribute" when the path names one whole,
	// "" for a plain attribute.
	whole string
	// repeated is the path of the first block on the way that holds several
	// objects, "" when each holds one.
	repeated string
}

// resolve finds the attribute or the block path names in b, resource type
// t's block: each segment but the last a block or a nested attribute.
func resolve(t string, b tofu.Block, path string) (ruleTarget, error) {
	tg := ruleTarget{segs: strings.Split(path, ".")}
	cur := b
	for i, seg := range tg.segs {
		at := strings.Join(tg.segs[:i+1], ".")
		last := i == len(tg.segs)-1
		var nb tofu.NestedBlock
		if a, ok := cur.Attributes[seg]; ok {
			if last {
				tg.attr = a
				if a.Nested != nil {
					tg.whole = "nested attribute"
				}
				return tg, nil
			}
			if a.Nested == nil {
				return tg, fmt.Errorf("%s is an attribute: nothing under it", at)
			}
			nb = *a.Nested
		} else if blk, ok := cur.Blocks[seg]; ok {
			if last {
				tg.attr = tofu.Attribute{Usage: tofu.UsageOptional, Nested: &blk, Description: blk.Description}
				tg.whole = "block"
				return tg, nil
			}
			nb = blk
		} else if i == 0 {
			return tg, fmt.Errorf("%s has no attribute %q a caller could set", t, seg)
		} else {
			return tg, fmt.Errorf("%s has no block or attribute %q", strings.Join(tg.segs[:i], "."), seg)
		}
		if tg.repeated == "" && !unique(nb) {
			tg.repeated = at
		}
		cur = nb.Block
	}
	return tg, nil // not reached: strings.Split gives at least one segment
}

// unique reports whether a block holds one object at most: a single or a
// group, or a list or set of at most one, as SDKv2 writes a single block.
func unique(nb tofu.NestedBlock) bool {
	switch nb.Nesting {
	case tofu.NestingSingle, tofu.NestingGroup:
		return true
	case tofu.NestingList, tofu.NestingSet:
		return nb.MaxItems == 1
	}
	return false
}

// nestedOf is the block, or the nested attribute, name of b.
func nestedOf(b tofu.Block, name string) (tofu.NestedBlock, bool) {
	if nb, ok := b.Blocks[name]; ok {
		return nb, true
	}
	if a, ok := b.Attributes[name]; ok && a.Nested != nil {
		return *a.Nested, true
	}
	return tofu.NestedBlock{}, false
}

// place puts r at segs in rs, keeping the rules already under its name.
func place(rs map[string]rule, segs []string, r rule) {
	name := segs[0]
	if len(segs) == 1 {
		r.Nested = rs[name].Nested
		rs[name] = r
		return
	}
	n := rs[name]
	if n.Nested == nil {
		n.Nested = map[string]rule{}
	}
	place(n.Nested, segs[1:], r)
	rs[name] = n
}

// fillable reports whether the rules rs give all one object of block nb
// requires, which the request may then leave out: when the block is
// required, it is created and the rules fill it. A block of several
// objects at least, or a map, is not.
func fillable(nb tofu.NestedBlock, rs map[string]rule) bool {
	if nb.Nesting == tofu.NestingMap || nb.MinItems > 1 || !gives(rs) {
		return false
	}
	for name, a := range nb.Attributes {
		r := rs[name]
		if a.Usage == tofu.UsageRequired && r.Value == nil && r.Default == nil &&
			(a.Nested == nil || !fillable(*a.Nested, r.Nested)) {
			return false
		}
	}
	for name, sub := range nb.Blocks {
		if r := rs[name]; sub.MinItems > 0 && r.Default == nil && !fillable(sub, r.Nested) {
			return false
		}
	}
	return true
}

// gives reports whether a rule in rs, or under one, gives a value or a
// default.
func gives(rs map[string]rule) bool {
	for _, r := range rs {
		if r.Value != nil || r.Default != nil || gives(r.Nested) {
			return true
		}
	}
	return false
}

// required reports whether block or nested attribute name of b must be in
// the request, its rules rs: a default, or rules that fill it, make it
// optional.
func required(b tofu.Block, name string, r rule) bool {
	if r.Default != nil || r.Value != nil {
		return false
	}
	if nb, ok := b.Blocks[name]; ok {
		return nb.MinItems > 0 && !fillable(nb, r.Nested)
	}
	a, ok := b.Attributes[name]
	return ok && a.Usage == tofu.UsageRequired && (a.Nested == nil || !fillable(*a.Nested, r.Nested))
}

// mandatory reports whether the provider requires block or nested
// attribute name of b, whatever the rules.
func mandatory(b tofu.Block, name string) bool {
	if nb, ok := b.Blocks[name]; ok {
		return nb.MinItems > 0
	}
	a, ok := b.Attributes[name]
	return ok && a.Usage == tofu.UsageRequired
}

// hasValue reports whether a rule in rs, or under one, fixes a value.
func hasValue(rs map[string]rule) bool {
	for _, r := range rs {
		if r.Value != nil || hasValue(r.Nested) {
			return true
		}
	}
	return false
}

// creatable checks that a value under a block can create it when the
// request has none: the block's other required attributes and blocks have
// a value or a default. A block the contract requires is in every request,
// and never created, unless the block it is in may be: inParent says that
// the objects of b may be created.
func creatable(b tofu.Block, rs map[string]rule, prefix string, inParent bool) error {
	for _, name := range sortedKeys(rs) {
		r := rs[name]
		// A block's default gives it first, complete checks what it holds.
		if !hasValue(r.Nested) || r.Default != nil {
			continue
		}
		nb, ok := nestedOf(b, name)
		if !ok {
			continue
		}
		path := joinPath(prefix, name)
		created := inParent || !required(b, name, r)
		if created {
			for _, an := range sortedKeys(nb.Attributes) {
				if required(nb.Block, an, r.Nested[an]) {
					return fmt.Errorf("a value creates %s when the request has none, but %s needs %s: give it a value or a default", path, path, an)
				}
			}
			for _, bn := range sortedKeys(nb.Blocks) {
				if sub := r.Nested[bn]; required(nb.Block, bn, sub) && !hasValue(sub.Nested) {
					return fmt.Errorf("a value creates %s when the request has none, but %s needs the block %s", path, path, bn)
				}
			}
		}
		if err := creatable(nb.Block, r.Nested, path, created); err != nil {
			return err
		}
	}
	return nil
}

// sampleNamespace stands for the namespace when the start evaluates a
// default that reads ns.
const sampleNamespace = "namespace"

// complete checks the defaults of blocks and nested attributes that do not
// read the request: each object they give holds the attributes and blocks
// it requires, or a rule under it gives them. One that reads ns is
// evaluated for a sample namespace; if that fails, the request checks it.
func complete(b tofu.Block, rs map[string]rule, prefix string) error {
	for _, name := range sortedKeys(rs) {
		r := rs[name]
		nb, ok := nestedOf(b, name)
		if !ok {
			continue
		}
		path := joinPath(prefix, name)
		if r.Default != nil && !r.Default.readsSpec {
			v, err := r.Default.eval(sampleNamespace, nil)
			if err != nil && r.Default.constant {
				return fmt.Errorf("%s: default: %w", path, err)
			}
			if err != nil {
				v = nil // known for a real namespace only
			}
			for _, el := range elements(nb, v) {
				if err := holds(nb.Block, r.Nested, el, path); err != nil {
					return fmt.Errorf("%s: default: %w", path, err)
				}
			}
		}
		if err := complete(nb.Block, r.Nested, path); err != nil {
			return err
		}
	}
	return nil
}

// holds checks that el, an object of block b at path, has what b requires,
// or that a rule in rs gives it; and so on in the objects it holds.
func holds(b tofu.Block, rs map[string]rule, el map[string]any, path string) error {
	for _, name := range sortedKeys(b.Attributes) {
		a, r := b.Attributes[name], rs[name]
		v := el[name]
		if absent(v) {
			if required(b, name, r) {
				return fmt.Errorf("gives no %s, which %s needs", name, path)
			}
			continue
		}
		if a.Nested != nil {
			for _, sub := range elements(*a.Nested, v) {
				if err := holds(a.Nested.Block, r.Nested, sub, path+"."+name); err != nil {
					return err
				}
			}
		}
	}
	for _, name := range sortedKeys(b.Blocks) {
		nb, r := b.Blocks[name], rs[name]
		v := el[name]
		if absent(v) {
			if required(b, name, r) && !hasValue(r.Nested) {
				return fmt.Errorf("gives no block %s, which %s needs", name, path)
			}
			continue
		}
		for _, sub := range elements(nb, v) {
			if err := holds(nb.Block, r.Nested, sub, path+"."+name); err != nil {
				return err
			}
		}
	}
	return nil
}

// elements are the objects block nb holds in v.
func elements(nb tofu.NestedBlock, v any) []map[string]any {
	var out []map[string]any
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
	case map[string]any:
		if nb.Nesting != tofu.NestingMap {
			return []map[string]any{v}
		}
		for _, k := range sortedKeys(v) {
			if m, ok := v[k].(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// absent reports whether a request leaves v out: null, or an empty list or
// map, as a block the request does not give.
func absent(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

func joinPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

// pathNames are the attribute and block names of a plan's change path,
// such as network_interface[0].ip_config[1].address or labels["a.b"],
// without its indexes and keys.
func pathNames(p string) []string {
	var names []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			names = append(names, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '.':
			flush()
		case '[':
			flush()
			quoted := false
			for i++; i < len(p); i++ {
				if quoted && p[i] == '\\' {
					i++
					continue
				}
				if p[i] == '"' {
					quoted = !quoted
				}
				if p[i] == ']' && !quoted {
					break
				}
			}
		default:
			cur.WriteByte(p[i])
		}
	}
	flush()
	return names
}

// impliedType is the type of an attribute's value, as the provider's JSON
// encoding gives it.
func impliedType(a tofu.Attribute) cty.Type {
	if a.Nested == nil {
		if a.Type == cty.NilType {
			return cty.DynamicPseudoType
		}
		return a.Type
	}
	return nestedType(*a.Nested)
}

func nestedType(nb tofu.NestedBlock) cty.Type {
	obj := blockType(nb.Block)
	switch nb.Nesting {
	case tofu.NestingList:
		return cty.List(obj)
	case tofu.NestingSet:
		return cty.Set(obj)
	case tofu.NestingMap:
		return cty.Map(obj)
	}
	return obj
}

func blockType(b tofu.Block) cty.Type {
	attrs := make(map[string]cty.Type, len(b.Attributes)+len(b.Blocks))
	for name, a := range b.Attributes {
		attrs[name] = impliedType(a)
	}
	for name, nb := range b.Blocks {
		attrs[name] = nestedType(nb)
	}
	return cty.Object(attrs)
}

// fits checks that e gives what an attribute of type want takes, as the
// provider decodes its JSON: a string takes a number or a bool too, a
// number or a bool a string only if it reads as one, which only the one
// result of a constant tells; that result is also checked against the
// rule's constraints. What CEL only knows at run time, spec's attributes
// say, passes.
func (r rule) fits(e *expr, want cty.Type) error {
	if e.constant {
		v, err := e.eval("", nil)
		if err != nil {
			return fmt.Errorf("%s: %w", e.source, err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("%s: %w", e.source, err)
		}
		if _, err := ctyjson.Unmarshal(raw, want); err != nil {
			return fmt.Errorf("gives %s, which is no %s: %v", raw, want.FriendlyName(), err)
		}
		return r.check(v)
	}
	if !celFits(e.out, want) {
		return fmt.Errorf("gives a %s, the attribute is %s", e.out, want.FriendlyName())
	}
	return nil
}

func celFits(t *cel.Type, want cty.Type) bool {
	if t == nil || want == cty.DynamicPseudoType {
		return true
	}
	params := t.Parameters()
	switch t.Kind() {
	case types.StringKind, types.BytesKind, types.TimestampKind, types.DurationKind:
		return want == cty.String
	case types.IntKind, types.UintKind, types.DoubleKind:
		return want == cty.Number || want == cty.String
	case types.BoolKind:
		return want == cty.Bool || want == cty.String
	case types.ListKind:
		switch {
		case want.IsListType() || want.IsSetType():
			return len(params) == 0 || celFits(params[0], want.ElementType())
		case want.IsTupleType():
			return true
		}
		return false
	case types.MapKind:
		switch {
		case want.IsMapType():
			return len(params) < 2 || celFits(params[1], want.ElementType())
		case want.IsObjectType():
			return true
		}
		return false
	}
	return true // dyn, null, an optional: known at run time only
}
