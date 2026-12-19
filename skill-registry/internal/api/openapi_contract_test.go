package api_test

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

// The served OpenAPI document (internal/api/openapi.yaml, embedded and returned by GET /api/v1/openapi.yaml)
// is a contract. These tests keep it parseable as OpenAPI, not merely as YAML, and keep it in step with the
// router: an unquoted comma inside a YAML flow mapping (`{ description: a, b }`) is valid YAML but turns
// "b" into a stray key, which OpenAPI validators reject and which yaml.Unmarshal silently accepts.

var responseObjectKeys = map[string]bool{"description": true, "content": true, "headers": true, "links": true, "$ref": true}

var schemaObjectKeys = map[string]bool{
	"$ref": true, "type": true, "format": true, "description": true, "title": true, "enum": true, "default": true,
	"example": true, "examples": true, "properties": true, "additionalProperties": true, "required": true,
	"items": true, "allOf": true, "oneOf": true, "anyOf": true, "not": true, "nullable": true, "readOnly": true,
	"writeOnly": true, "deprecated": true, "minimum": true, "maximum": true, "exclusiveMinimum": true,
	"exclusiveMaximum": true, "minLength": true, "maxLength": true, "pattern": true, "minItems": true,
	"maxItems": true, "uniqueItems": true, "minProperties": true, "maxProperties": true, "multipleOf": true,
	"discriminator": true, "xml": true, "externalDocs": true,
}

func loadSpecNode(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("openapi.yaml is not valid YAML: %v", err)
	}
	return doc
}

func checkSchema(t *testing.T, where string, v any) {
	t.Helper()
	s, ok := v.(map[string]any)
	if !ok {
		t.Errorf("%s: schema is %T, not an object", where, v)
		return
	}
	for k, child := range s {
		if strings.HasPrefix(k, "x-") {
			continue
		}
		if !schemaObjectKeys[k] {
			t.Errorf("%s: unknown schema keyword %q (unquoted comma in a flow mapping?)", where, k)
			continue
		}
		switch k {
		case "properties":
			props, ok := child.(map[string]any)
			if !ok {
				t.Errorf("%s.properties is %T", where, child)
				continue
			}
			for name, p := range props {
				checkSchema(t, where+".properties."+name, p)
			}
		case "items", "not":
			checkSchema(t, where+"."+k, child)
		case "additionalProperties":
			if _, isBool := child.(bool); !isBool {
				checkSchema(t, where+"."+k, child)
			}
		case "allOf", "oneOf", "anyOf":
			list, _ := child.([]any)
			for _, item := range list {
				checkSchema(t, where+"."+k, item)
			}
		case "description":
			if _, isString := child.(string); !isString {
				t.Errorf("%s.description is %T, not a string", where, child)
			}
		}
	}
}

func checkContentSchemas(t *testing.T, where string, content any) {
	t.Helper()
	media, _ := content.(map[string]any)
	for mt, m := range media {
		if mm, ok := m.(map[string]any); ok && mm["schema"] != nil {
			checkSchema(t, where+".content."+mt+".schema", mm["schema"])
		}
	}
}

func TestOpenAPISpecObjectsAreWellFormed(t *testing.T) {
	doc := loadSpecNode(t)
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.") {
		t.Fatalf("openapi version %q", v)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatal("no paths")
	}
	methods := map[string]bool{"get": true, "put": true, "post": true, "delete": true, "patch": true, "head": true, "options": true}
	for p, item := range paths {
		ops, _ := item.(map[string]any)
		for m, op := range ops {
			if !methods[m] {
				continue
			}
			o, _ := op.(map[string]any)
			where := strings.ToUpper(m) + " " + p
			if rb, ok := o["requestBody"].(map[string]any); ok {
				checkContentSchemas(t, where+".requestBody", rb["content"])
			}
			responses, ok := o["responses"].(map[string]any)
			if !ok || len(responses) == 0 {
				t.Errorf("%s: no responses", where)
				continue
			}
			for code, r := range responses {
				ro, ok := r.(map[string]any)
				if !ok {
					t.Errorf("%s %s: response is %T", where, code, r)
					continue
				}
				for k := range ro {
					if !responseObjectKeys[k] && !strings.HasPrefix(k, "x-") {
						t.Errorf("%s %s: unexpected response key %q (unquoted comma in a flow mapping?)", where, code, k)
					}
				}
				if _, isRef := ro["$ref"]; !isRef {
					if d, ok := ro["description"].(string); !ok || d == "" {
						t.Errorf("%s %s: response description must be a non-empty string", where, code)
					}
				}
				checkContentSchemas(t, where+" "+code, ro["content"])
			}
		}
	}
	components, _ := doc["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	for name, s := range schemas {
		checkSchema(t, "components.schemas."+name, s)
	}
}

// undocumentedRoutes are API routes that predate the contract check and are not yet described in the spec.
// The list may only shrink: a new route must be documented, and a documented or removed route must be
// taken off this list.
var undocumentedRoutes = map[string]bool{
	"DELETE /admin/users/{username}": true, "DELETE /artifacts/{kind}/{namespace}/{name}/star": true,
	"DELETE /artifacts/{kind}/{namespace}/{name}/versions/{version}": true, "DELETE /comments/{id}": true,
	"DELETE /namespaces/{namespace}/follow": true, "DELETE /namespaces/{namespace}/members/{username}": true,
	"DELETE /namespaces/{namespace}/webhooks/{id}": true, "DELETE /namespaces/{owner}/collections/{slug}": true,
	"DELETE /notifications/{id}": true, "GET /account/following": true, "GET /activations/{kind}/{namespace}/{name}": true,
	"GET /admin/namespaces": true, "GET /admin/users": true, "GET /artifacts/mcp/{namespace}/{name}/mcp.json": true,
	"GET /artifacts/{kind}/{namespace}/{name}/comments": true, "GET /artifacts/{kind}/{namespace}/{name}/stars": true,
	"GET /artifacts/{kind}/{namespace}/{name}/stats": true, "GET /artifacts/{kind}/{namespace}/{name}/versions/{version}/scan": true,
	"GET /artifacts/{namespace}/{name}/dependents": true, "GET /namespaces/{namespace}/feed": true,
	"GET /namespaces/{namespace}/follow": true, "GET /namespaces/{namespace}/insights": true,
	"GET /namespaces/{namespace}/pinned": true, "GET /namespaces/{namespace}/webhooks/{id}/deliveries": true,
	"GET /namespaces/{owner}/collections": true, "GET /namespaces/{owner}/collections/{slug}": true,
	"GET /notifications": true, "GET /openapi.yaml": true, "GET /publishers/top": true, "PATCH /account/password": true,
	"PATCH /account/profile": true, "PATCH /artifacts/{kind}/{namespace}/{name}": true,
	"PATCH /artifacts/{kind}/{namespace}/{name}/versions/{version}": true, "PATCH /comments/{id}": true,
	"PATCH /namespaces/{namespace}": true, "POST /admin/users": true, "POST /artifacts/{kind}/{namespace}/{name}/comments": true,
	"POST /artifacts/{kind}/{namespace}/{name}/star": true, "POST /artifacts/{kind}/{namespace}/{name}/transfer": true,
	"POST /collections": true, "POST /namespaces/{namespace}/follow": true, "POST /namespaces/{namespace}/webhooks/{id}/test": true,
	"PUT /admin/namespaces/{namespace}/verify": true, "PUT /admin/users/{username}/role": true,
	"PUT /namespaces/{namespace}/pinned": true, "PUT /namespaces/{owner}/collections/{slug}": true, "PUT /notifications/read": true,
}

func TestOpenAPISpecMatchesRouter(t *testing.T) {
	doc := loadSpecNode(t)
	paths, _ := doc["paths"].(map[string]any)
	param := regexp.MustCompile(`\{([^}:]+)(:[^}]*)?\}`)

	routed := map[string]bool{}
	err := chi.Walk(newTestRouter(t), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(route, "/api/v1/") {
			return nil
		}
		p := param.ReplaceAllString(strings.TrimSuffix(strings.TrimPrefix(route, "/api/v1"), "/"), "{$1}")
		routed[method+" "+p] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var stale, missing, listedButDocumented []string
	documented := map[string]bool{}
	for p, item := range paths {
		ops, _ := item.(map[string]any)
		for m := range ops {
			if m == "parameters" || strings.HasPrefix(m, "x-") || m == "summary" || m == "description" {
				continue
			}
			key := strings.ToUpper(m) + " " + p
			documented[key] = true
			if !routed[key] {
				stale = append(stale, key)
			}
		}
	}
	for key := range routed {
		if !documented[key] && !undocumentedRoutes[key] {
			missing = append(missing, key)
		}
	}
	for key := range undocumentedRoutes {
		if documented[key] || !routed[key] {
			listedButDocumented = append(listedButDocumented, key)
		}
	}
	sort.Strings(stale)
	sort.Strings(missing)
	sort.Strings(listedButDocumented)
	for _, k := range stale {
		t.Errorf("spec documents %s but the router has no such route", k)
	}
	for _, k := range missing {
		t.Errorf("route %s is not documented in openapi.yaml", k)
	}
	for _, k := range listedButDocumented {
		t.Errorf("%s is documented or no longer routed: remove it from undocumentedRoutes", k)
	}

	// The trust/evidence surface added with server-verified statuses must stay documented.
	for _, k := range []string{
		"GET /artifacts/{kind}/{namespace}/{name}/versions/{version}/evidence",
		"GET /artifacts/{kind}/{namespace}/{name}/versions/{version}/evidence/{digest}",
		"GET /skills/{namespace}/{name}/versions/{version}/evidence",
		"GET /skills/{namespace}/{name}/versions/{version}/evidence/{digest}",
		"GET /artifacts/{kind}/{namespace}/{name}/resolve",
		"GET /namespaces/{namespace}/keys",
		"POST /namespaces/{namespace}/keys",
		"POST /namespaces/{namespace}/keys/rotate",
		"POST /namespaces/{namespace}/keys/revoke",
	} {
		if !documented[k] || !routed[k] {
			t.Errorf("trust endpoint %s: documented=%v routed=%v", k, documented[k], routed[k])
		}
	}
}
