package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/infrapi/kut/pkg/mcp"
)

// mcpConfig serves the API to AI agents over the Model Context Protocol, at
// <root>/-/mcp: a tool per operation of the contract, read only unless
// writes is true, a document per resource type and data source and two
// prompts per resource type, generated, and the context below. Served
// without an mcp section too; enabled: false turns it off.
//
//	mcp:
//	  enabled: true
//	  instructions: |
//	    A namespace is a team's Grafana organization. Plan before you change a folder.
//	  writes: false                   # true: the agent may create, update and delete
//	  documents:
//	    - name: folders
//	      title: Folders
//	      file: docs/folders.md       # relative to this file
//	  prompts:
//	    - name: check-drift
//	      description: Check a folder against its spec
//	      text: Read the folder, then plan it with the spec I give you.
type mcpConfig struct {
	// Enabled is true when unset.
	Enabled      *bool         `yaml:"enabled"`
	Instructions string        `yaml:"instructions"`
	Writes       bool          `yaml:"writes"`
	Documents    []mcpDocument `yaml:"documents"`
	Prompts      []mcpPrompt   `yaml:"prompts"`
	// Bridges are other MCP servers whose tools the API serves (bridges.go).
	Bridges []bridgeConfig `yaml:"bridges"`
}

type mcpDocument struct {
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Description string `yaml:"description"`
	// File holds the document, relative to the configuration file; or
	// Content.
	File    string `yaml:"file"`
	Content string `yaml:"content"`
}

type mcpPrompt struct {
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Description string `yaml:"description"`
	// Text is the request; or File, relative to the configuration file.
	Text string `yaml:"text"`
	File string `yaml:"file"`
}

var mcpName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// load checks the names and reads the files, relative to dir.
func (m *mcpConfig) load(dir string) error {
	read := func(kind, name, file string, inline *string) error {
		if !mcpName.MatchString(name) {
			return fmt.Errorf("%s %q: want a name of lower case letters, digits, - and _", kind, name)
		}
		switch {
		case file != "" && *inline != "":
			return fmt.Errorf("%s %s: file or inline text, not both", kind, name)
		case file != "":
			path := file
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			b, err := os.ReadFile(path) // #nosec G304 G703 -- a path of the operator's configuration
			if err != nil {
				return fmt.Errorf("%s %s: %w", kind, name, err)
			}
			*inline = string(b)
		case *inline == "":
			return fmt.Errorf("%s %s: no file nor text", kind, name)
		}
		return nil
	}
	seen := map[string]bool{}
	for i := range m.Documents {
		d := &m.Documents[i]
		if seen["d:"+d.Name] {
			return fmt.Errorf("document %s twice", d.Name)
		}
		seen["d:"+d.Name] = true
		if err := read("document", d.Name, d.File, &d.Content); err != nil {
			return err
		}
	}
	for i := range m.Prompts {
		p := &m.Prompts[i]
		if seen["p:"+p.Name] {
			return fmt.Errorf("prompt %s twice", p.Name)
		}
		seen["p:"+p.Name] = true
		if err := read("prompt", p.Name, p.File, &p.Text); err != nil {
			return err
		}
	}
	return nil
}

// enabled: no section, or one without enabled: false.
func (m *mcpConfig) enabled() bool {
	return m == nil || m.Enabled == nil || *m.Enabled
}

// mcpOptions are the MCP server's options: what Mergen generates, how its
// tools map to the provider and a document per type, then the configured
// context, whose documents and prompts replace generated ones of the same
// name.
func mcpOptions(f configFile, a *api, bs *bridges) (mcp.Options, error) {
	m := f.MCP
	if m == nil {
		m = &mcpConfig{}
	}
	if !m.enabled() {
		return mcp.Options{}, errors.New("mcp is disabled")
	}
	// The entries with tools: not those whose mcp is false.
	types := make([]string, 0, len(a.types))
	for t := range a.types {
		if !f.Types[t].mcpOff() {
			types = append(types, t)
		}
	}
	sort.Strings(types)
	sources := make([]string, 0, len(a.dataSources))
	for t := range a.dataSources {
		if !f.DataSources[t].mcpOff() {
			sources = append(sources, t)
		}
	}
	sort.Strings(sources)
	// writes is each resource's: its own mcp.writes, else the server's.
	writes := func(t string) bool {
		if r := f.Types[t].MCP; r != nil && r.Writes != nil {
			return *r.Writes
		}
		return m.Writes
	}
	var writable []string
	for _, t := range types {
		if writes(t) {
			writable = append(writable, t)
		}
	}

	docs := map[string]mcp.Document{}
	for _, t := range types {
		docs[t] = mcp.Document{Name: t, Title: t, Description: "The " + t + " resource type: its attributes, who sets them, their constraints, a minimal body", Content: []byte(a.typeDoc(t, writes(t)))}
	}
	for _, ds := range sources {
		docs[ds] = mcp.Document{Name: ds, Title: ds + " (data source)", Description: "The " + ds + " data source: its arguments and its answer", Content: []byte(a.dataDoc(ds))}
	}
	for _, d := range m.Documents {
		docs[d.Name] = mcp.Document{Name: d.Name, Title: d.Title, Description: d.Description, Content: []byte(d.Content)}
	}
	prompts := map[string]mcp.Prompt{}
	for _, t := range types {
		for _, p := range a.typePrompts(t) {
			prompts[p.Name] = mcp.Prompt{Name: p.Name, Title: p.Title, Description: p.Description, Text: p.Text}
		}
	}
	for _, p := range m.Prompts {
		prompts[p.Name] = mcp.Prompt{Name: p.Name, Title: p.Title, Description: p.Description, Text: p.Text}
	}

	var b strings.Builder
	of := fmt.Sprintf("the Terraform provider %q", a.providers[0])
	if len(a.providers) > 1 {
		of = "the Terraform providers " + strings.Join(a.providers, ", ")
	}
	fmt.Fprintf(&b, "These tools manage the resources of %s, by namespace: every path has a namespace, and a resource is only reachable in the namespace it was created in.\n", of)
	fmt.Fprintf(&b, "Resources: %s.\n", strings.Join(a.labels(types, a.served), ", "))
	if len(sources) > 0 {
		fmt.Fprintf(&b, "Data sources, read only: %s.\n", strings.Join(a.labels(sources, a.dataServed), ", "))
	}
	b.WriteString("Nothing lists the resources of a type: keep the id a create returns; get_ tools read one by its id.\n")
	b.WriteString("plan_ tools are dry runs: they say what a create or an update would change, from the resource as it is now, and apply nothing. Planning an update with the spec a resource was created with shows what changed outside of the API (its drift).\n")
	switch {
	case len(writable) == 0:
		b.WriteString("This server is read only: you cannot create, change nor delete anything.\n")
	case len(writable) < len(types):
		fmt.Fprintf(&b, "You may create, change and delete these resources only: %s; the others are read only.\n", strings.Join(a.labels(writable, a.served), ", "))
		b.WriteString("Plan a change with its plan_ tool and show the plan before you make it.\n")
	default:
		b.WriteString("Plan a change with its plan_ tool and show the plan before you make it.\n")
	}
	b.WriteString("An error is an RFC 9457 problem: its detail says what went wrong, its solution what to do, retryable whether trying again may work.\n")
	b.WriteString("\nBefore you write the spec of a resource type, read its document, resource doc://<type> (doc://" + strings.Join(types, ", doc://") + "): its attributes, which are yours to set, their constraints, a minimal body.\n")
	var own []string
	for _, d := range m.Documents {
		own = append(own, fmt.Sprintf("doc://%s (%s)", d.Name, firstOf(d.Title, d.Description, d.Name)))
	}
	if len(own) > 0 {
		b.WriteString("Also read, when it bears on the request: " + strings.Join(own, ", ") + ".\n")
	}
	if bs != nil {
		if d := bs.describe(f); d != "" {
			b.WriteString("\n" + d)
		}
	}
	if m.Instructions != "" {
		b.WriteString("\n" + m.Instructions)
	}

	owners := a.operationOwners()
	opts := mcp.Options{
		Name:         "mergen-" + f.apiName(),
		Version:      version(),
		Instructions: b.String(),
		Writes:       m.Writes,
		// an entry whose mcp is false has no tool
		Include: func(op mcp.Operation) bool {
			o, ok := owners[op.Method+" "+op.Path]
			if !ok {
				return true
			}
			if o.data {
				return !f.DataSources[o.name].mcpOff()
			}
			return !f.Types[o.name].mcpOff()
		},
		// a resource's create, update and delete per its own writes
		WritesFor: func(op mcp.Operation) bool {
			if o, ok := owners[op.Method+" "+op.Path]; ok && !o.data {
				return writes(o.name)
			}
			return m.Writes
		},
	}
	if bs != nil {
		opts.Tools = bs.tools()
	}
	for _, name := range sortedKeys(docs) {
		opts.Documents = append(opts.Documents, docs[name])
	}
	for _, name := range sortedKeys(prompts) {
		opts.Prompts = append(opts.Prompts, prompts[name])
	}
	return opts, nil
}

// owner is the resource or data source an operation of the contract serves.
type owner struct {
	name string
	data bool
}

// operationOwners maps each operation of the contract, "<METHOD> <path>", to
// the resource or data source it serves: a resource's create on its
// collection, its get, update and delete on {id}; a data source's lookup,
// a GET on its own collection, which may be a resource's.
func (a *api) operationOwners() map[string]owner {
	out := map[string]owner{}
	for t := range a.types {
		out[http.MethodPost+" "+a.base(t)] = owner{name: t}
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			out[m+" "+a.base(t)+"/{id}"] = owner{name: t}
		}
	}
	for ds := range a.dataSources {
		out[http.MethodGet+" "+a.dataBase(ds)] = owner{name: ds, data: true}
	}
	return out
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
