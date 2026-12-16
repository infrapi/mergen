package main

import (
	"fmt"
	"net/http"
	"sort"

	infraerrors "github.com/infrapi/kut/pkg/errors"
	"github.com/infrapi/kut/pkg/tofu"
)

// schemaSource is what loadSchemas needs from a running provider;
// *tofu.Provider has it.
type schemaSource interface {
	ResourceTypes() []string
	ResourceSchema(resourceType string) (tofu.Block, error)
	DataSourceTypes() []string
	DataSourceSchema(dataSource string) (tofu.Block, error)
}

// loadSchemas reads each resource's schema, its type's, from its provider,
// by name.
func loadSchemas(sources map[string]schemaSource, served map[string]served) (map[string]tofu.Block, error) {
	out := map[string]tofu.Block{}
	for name, sv := range served {
		p := sources[sv.provider]
		b, err := p.ResourceSchema(sv.typ)
		if infraerrors.ErrorCode(err) == http.StatusNotFound {
			known := p.ResourceTypes()
			sort.Strings(known)
			return nil, fmt.Errorf("resources.%s: provider %s has no resource type %q (it has %d, e.g. %v)", name, sv.provider, sv.typ, len(known), known[:min(5, len(known))])
		}
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	return out, nil
}

// loadDataSchemas reads each data source's schema, its type's, from its
// provider, by name.
func loadDataSchemas(sources map[string]schemaSource, served map[string]served) (map[string]tofu.Block, error) {
	out := map[string]tofu.Block{}
	for name, sv := range served {
		p := sources[sv.provider]
		b, err := p.DataSourceSchema(sv.typ)
		if infraerrors.ErrorCode(err) == http.StatusNotFound {
			known := p.DataSourceTypes()
			sort.Strings(known)
			return nil, fmt.Errorf("data_sources.%s: provider %s has no data source %q (it has %d, e.g. %v)", name, sv.provider, sv.typ, len(known), known[:min(5, len(known))])
		}
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	return out, nil
}
