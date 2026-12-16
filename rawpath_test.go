package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/infrapi/kut/pkg/auth"
	"github.com/infrapi/kut/pkg/config"
	"github.com/infrapi/kut/pkg/server"
)

// A provider may give a resource a composite id holding a '/'
// (eu-west/reboot). Sent as %2F, kut's server routes it as one {id}: through the
// contract, the authentication and the RBAC, the handler and the provider
// get it unescaped, and the RBAC is asked about the resource type, not about
// a part of the id. A raw '/' is no route.
func TestCompositeID(t *testing.T) {
	var checked []auth.AuthorizeRequest
	svc := authService(t, &checked)
	client, err := auth.NewClient(auth.ClientOptions{BaseURL: svc.URL})
	require.NoError(t, err)

	t.Setenv("INFRAPI_CONFIG_DOTENV_FILE", "packaging/example.env")
	vars, err := config.NewConfig()
	require.NoError(t, err)
	cfg, err := vars.GetAppConfig()
	require.NoError(t, err)

	a := testAPI(t)
	a.bearer = true
	contract, err := json.Marshal(a.document())
	require.NoError(t, err)
	e, err := server.NewServerGin(cfg, []string{"/grafana/v1"},
		server.WithOpenAPI(server.OpenAPISpec{Name: "grafana v1", Path: "grafana/v1.json", Content: contract}),
		server.WithAuth(client.Middleware()))
	require.NoError(t, err)
	p := newFakeProvider()
	h := newHandlers(a, oneProvider(newShared(p, 10), time.Minute))
	h.access = &access{checker: client, api: "grafana.infrapi.io"}
	h.routes(e)

	const id = "eu-west/reboot"
	p.objects[id] = map[string]any{"id": id, "org_id": "acme", "title": "Ops", "uid": "Ops",
		"permission": []any{map[string]any{"role": "Viewer"}}}
	const item = "/grafana/v1/namespaces/acme/folder/eu-west%2Freboot"

	code, body := doAs(t, e, "good", http.MethodGet, item, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, id, body["id"])

	code, body = doAs(t, e, "good", http.MethodPut, item, `{"title":"Ops","permission":[{"role":"Editor"}]}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "Editor", p.objects[id]["permission"].([]any)[0].(map[string]any)["role"])

	code, body = doAs(t, e, "good", http.MethodDelete, item, "")
	require.Equal(t, http.StatusNoContent, code, body)
	assert.NotContains(t, p.objects, id)

	require.Len(t, checked, 3)
	for i, verb := range []string{"get", "update", "delete"} {
		assert.Equal(t, auth.AuthorizeRequest{Namespace: "acme", Api: "grafana.infrapi.io", Resource: "folder", Verb: verb}, checked[i],
			"the folder type, never a part of the id such as the action reboot")
	}

	req := httptest.NewRequest(http.MethodGet, "/grafana/v1/namespaces/acme/folder/eu-west/reboot", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code, "a raw / in an id")

	// A flat id, as before.
	code, body = doAs(t, e, "good", http.MethodPost, "/grafana/v1/namespaces/acme/folder", `{"title":"Ops","permission":[{"role":"Viewer"}]}`)
	require.Equal(t, http.StatusCreated, code, body)
	code, body = doAs(t, e, "good", http.MethodGet, "/grafana/v1/namespaces/acme/folder/"+body["id"].(string), "")
	assert.Equal(t, http.StatusOK, code, body)
}
