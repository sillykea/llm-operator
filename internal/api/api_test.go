package api

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestDefaults(t *testing.T) {
	s := Spec{Model: "meta-llama/Llama-3.1-8B-Instruct", Gateway: &Gateway{Aliases: []string{"chat"}}}.Defaulted()
	if s.ServedName != "llama-3.1-8b-instruct" || s.Image != DefaultImage || s.GPUs != 1 || s.NodePool != "gpu" {
		t.Errorf("defaults %+v", s)
	}
	if *s.Scaling.MinReplicas != 0 || s.Scaling.MaxReplicas != 4 || s.Scaling.TargetQueueDepth != 25 {
		t.Errorf("scaling %+v (min %d)", s.Scaling, *s.Scaling.MinReplicas)
	}
	if s.Gateway.TimeoutSeconds != 30 || s.Scaling.CooldownSeconds != 600 || s.Scaling.ActivationRequestsPerMinute != 3 {
		t.Errorf("gateway %+v", s.Gateway)
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("defaulted spec should be valid: %v", errs)
	}
}

func TestDefaultedDoesNotChangeTheOriginal(t *testing.T) {
	orig := Spec{Model: "a/b", Gateway: &Gateway{Aliases: []string{"x"}}}
	d := orig.Defaulted()
	d.Gateway.Aliases[0] = "changed"
	d.Gateway.TimeoutSeconds = 99
	if orig.Gateway.Aliases[0] != "x" || orig.Gateway.TimeoutSeconds != 0 {
		t.Fatal("Defaulted aliased the original's gateway")
	}
}

func TestValidate(t *testing.T) {
	five, two := 5, 2
	cases := map[string]Spec{
		"model":       {Model: "not a model!"},
		"gpus":        {Model: "a/b", GPUs: 9},
		"minReplicas": {Model: "a/b", Scaling: Scaling{MinReplicas: &five, MaxReplicas: two}},
		"aliases":     {Model: "a/b", Gateway: &Gateway{}},
		"twice":       {Model: "a/b", Gateway: &Gateway{Aliases: []string{"x", "x"}}},
		"fallback":    {Model: "a/b", Gateway: &Gateway{Aliases: []string{"x"}, Fallback: []Target{{Provider: "openai"}}}},
		"negative":    {Model: "a/b", Cost: Cost{MonthlyBudgetUSD: -1}},
	}
	for want, s := range cases {
		errs := s.Defaulted().Validate()
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), want) {
			t.Errorf("%s: got %v", want, errs)
		}
	}
}

// Every field of the Go types must be in the CRD's schema and the other way
// round, or the API server would prune fields the operator reads.
func TestSchemaMatchesTypes(t *testing.T) {
	var walk func(path string, typ reflect.Type, schema Map)
	walk = func(path string, typ reflect.Type, schema Map) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
			if typ.Kind() == reflect.Struct {
				if items, ok := get(schema, "items").(Map); ok {
					schema = items
				}
			}
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		props, _ := get(schema, "properties").(Map)
		var goFields, schemaFields []string
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			goFields = append(goFields, name)
			if sub, ok := get(props, name).(Map); ok {
				walk(path+"."+name, f.Type, sub)
			}
		}
		for _, kv := range props {
			schemaFields = append(schemaFields, kv.Key)
		}
		sort.Strings(goFields)
		sort.Strings(schemaFields)
		if !reflect.DeepEqual(goFields, schemaFields) {
			t.Errorf("%s: Go fields %v, schema fields %v", path, goFields, schemaFields)
		}
	}
	props := get(Schema(), "properties").(Map)
	walk("spec", reflect.TypeOf(Spec{}), get(props, "spec").(Map))
	walk("status", reflect.TypeOf(Status{}), get(props, "status").(Map))
}

func get(m Map, key string) any {
	for _, kv := range m {
		if kv.Key == key {
			return kv.Value
		}
	}
	return nil
}

func TestCRDFileIsUpToDate(t *testing.T) {
	b, err := os.ReadFile("../../config/crd/llmdeployments.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != YAML(CRD()) {
		t.Fatal("config/crd/llmdeployments.yaml is out of date: run make crd")
	}
}

func TestYAML(t *testing.T) {
	got := YAML(Map{
		{"name", "x"},
		{"empty", Map{}},
		{"list", []any{Map{{"a", 1}, {"b", true}}, "plain"}},
		{"tricky", []string{"yes", "a: b", "", "#x"}},
		{"n", 0.8},
	})
	want := `name: x
empty: {}
list:
- a: 1
  b: true
- plain
tricky:
- "yes"
- "a: b"
- ""
- "#x"
n: 0.8
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
