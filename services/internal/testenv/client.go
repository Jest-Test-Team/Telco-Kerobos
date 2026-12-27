package testenv

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

type contract struct {
	mu       sync.Mutex
	doc      map[string]any
	compiler *jsonschema.Compiler
	cache    map[string]*jsonschema.Schema
}

const contractURL = "https://telcoguard.test/openapi.json"

var loadContract = sync.OnceValues(func() (*contract, error) {
	raw, err := os.ReadFile("../../../docs/api/openapi.yaml")
	if err != nil {
		return nil, err
	}
	var y any
	if err := yaml.Unmarshal(raw, &y); err != nil {
		return nil, err
	}
	j, err := json.Marshal(y)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	if err := c.AddResource(contractURL, doc); err != nil {
		return nil, err
	}
	return &contract{doc: doc.(map[string]any), compiler: c, cache: map[string]*jsonschema.Schema{}}, nil
})

func at(m any, path ...string) (map[string]any, bool) {
	for _, p := range path {
		o, ok := m.(map[string]any)
		if !ok {
			return nil, false
		}
		m = o[p]
	}
	o, ok := m.(map[string]any)
	return o, ok
}

func escape(s string) string {
	return url.PathEscape(strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1"))
}

var param = regexp.MustCompile(`\{[^}]+\}`)

// Check fails the test unless the response is one the contract describes for this operation.
func Check(t testing.TB, method, path string, status int, contentType string, body []byte) {
	t.Helper()
	c, err := loadContract()
	if err != nil {
		t.Errorf("contract: %v", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	paths, _ := at(c.doc, "paths")
	for template := range paths {
		if !regexp.MustCompile("^" + param.ReplaceAllString(template, "[^/]+") + "$").MatchString(path) {
			continue
		}
		pointer := []string{"paths", template, strings.ToLower(method), "responses", strconv.Itoa(status)}
		response, ok := at(c.doc, pointer...)
		if !ok {
			t.Errorf("%s %s: status %d is not in the contract (%s)", method, template, status, body)
			return
		}
		if ref, ok := response["$ref"].(string); ok {
			pointer = strings.Split(strings.TrimPrefix(ref, "#/"), "/")
			response, _ = at(c.doc, pointer...)
		}
		content, ok := at(response, "content")
		if !ok {
			return
		}
		media := strings.Split(contentType, ";")[0]
		if _, ok := content[media]; !ok {
			t.Errorf("%s %s %d: content type %q is not in the contract", method, template, status, media)
			return
		}
		pointer = append(pointer, "content", media, "schema")
		ref := contractURL + "#"
		for _, p := range pointer {
			ref += "/" + escape(p)
		}
		schema := c.cache[ref]
		if schema == nil {
			if schema, err = c.compiler.Compile(ref); err != nil {
				t.Errorf("contract schema %s: %v", ref, err)
				return
			}
			c.cache[ref] = schema
		}
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
		if err == nil {
			err = schema.Validate(value)
		}
		if err != nil {
			t.Errorf("%s %s %d does not match openapi.yaml: %v\n%s", method, template, status, err, body)
		}
		return
	}
	t.Errorf("%s %s is not a path of the contract", method, path)
}

// Request is one HTTP call. Key defaults to the first tenant's "full" key.
type Request struct {
	Method, Path       string
	Body               any // marshalled, unless it is a string or []byte
	Key, Binding, Idem string
	NoIdem, NoContract bool
	Headers            map[string]string
}

type Response struct {
	Status int
	Header http.Header
	Body   map[string]any
	Raw    []byte
}

func (r Response) String(field string) string { s, _ := r.Body[field].(string); return s }

// Binding is a session_binding for a named browser session.
func Binding(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Do sends the request and checks the response against the contract. It is safe to call from several
// goroutines.
func (e *Env) Do(q Request) Response {
	t := e.T
	t.Helper()
	var body []byte
	switch b := q.Body.(type) {
	case nil:
	case string:
		body = []byte(b)
	case []byte:
		body = b
	default:
		var err error
		if body, err = json.Marshal(b); err != nil {
			t.Error(err)
			return Response{}
		}
	}
	req, err := http.NewRequest(q.Method, e.URL+q.Path, bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return Response{}
	}
	if q.Key == "" {
		q.Key = e.Tenants[0].Keys[0].Key
	}
	if q.Key != "-" {
		req.Header.Set("Authorization", "Bearer "+q.Key)
	}
	if q.Binding != "" {
		req.Header.Set("TG-Session-Binding", q.Binding)
	}
	if q.Method == "POST" && !q.NoIdem {
		if q.Idem == "" {
			q.Idem = randomName("idem_key_0000_")
		}
		req.Header.Set("Idempotency-Key", q.Idem)
	}
	for k, v := range q.Headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return Response{}
	}
	defer res.Body.Close()
	out := Response{Status: res.StatusCode, Header: res.Header}
	out.Raw, _ = io.ReadAll(res.Body)
	_ = json.Unmarshal(out.Raw, &out.Body)
	if out.Status == 204 { // nothing to check against a schema
		q.NoContract = true
	}
	path := strings.Split(q.Path, "?")[0]
	if !q.NoContract {
		Check(t, q.Method, path, out.Status, res.Header.Get("Content-Type"), out.Raw)
	}
	if !strings.HasPrefix(path, "/.well-known/") && res.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: no Cache-Control: no-store", q.Method, path)
	}
	return out
}

// Valid says whether a document meets a schema of the contract's components.
func Valid(schema string, raw []byte) error {
	c, err := loadContract()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.compiler.Compile(contractURL + "#/components/schemas/" + schema)
	if err != nil {
		return err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return s.Validate(v)
}

// Validate checks a value against a schema of the contract, given as "#/components/schemas/...".
func Validate(t testing.TB, ref string, value any) error {
	t.Helper()
	c, err := loadContract()
	if err != nil {
		t.Fatalf("contract: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	schema, err := c.compiler.Compile(contractURL + ref)
	if err != nil {
		t.Fatalf("contract schema %s: %v", ref, err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(v)
}

// Example is one of the contract's response examples, as a fresh copy.
func Example(t testing.TB, path, method, status, name string) map[string]any {
	t.Helper()
	c, err := loadContract()
	if err != nil {
		t.Fatalf("contract: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	node, ok := at(c.doc, "paths", path, method, "responses", status, "content", "application/json", "examples", name, "value")
	if !ok {
		t.Fatalf("no example %s of %s %s %s", name, method, path, status)
	}
	raw, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
