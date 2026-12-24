package process

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The ProcessExitedEvent schema is written by hand in docs/fixopenapi.sh
// (swag cannot see a webhook body) and the SDKs generate their type from it,
// so it must list exactly the fields exitEvent sends.
func TestExitEventMatchesSpec(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string               `yaml:"required"`
				Properties map[string]interface{} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	schema, ok := spec.Components.Schemas["ProcessExitedEvent"]
	if !ok {
		t.Fatal("ProcessExitedEvent is missing from docs/openapi.yml: run make reference")
	}

	var fields, required []string
	typ := reflect.TypeOf(exitEvent{})
	for i := 0; i < typ.NumField(); i++ {
		name, opts, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
		if opts != "omitempty" {
			required = append(required, name)
		}
	}
	var props []string
	for name := range schema.Properties {
		props = append(props, name)
	}
	sort.Strings(fields)
	sort.Strings(required)
	sort.Strings(props)
	specRequired := append([]string(nil), schema.Required...)
	sort.Strings(specRequired)

	if !reflect.DeepEqual(fields, props) {
		t.Errorf("spec properties %v, exitEvent fields %v", props, fields)
	}
	if !reflect.DeepEqual(required, specRequired) {
		t.Errorf("spec required %v, exitEvent non-omitempty fields %v", specRequired, required)
	}
}

// Python SDK constructors take optional fields positionally in schema order,
// so docs/fixopenapi.sh keeps the callback fields after every existing
// ProcessRequest field.
func TestProcessRequestCallbackFieldsLast(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties yaml.Node `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	props := spec.Components.Schemas["ProcessRequest"].Properties.Content
	if len(props) == 0 {
		t.Fatal("ProcessRequest has no properties in docs/openapi.yml")
	}
	seenCallback := false
	for i := 0; i < len(props); i += 2 {
		name := props[i].Value
		if strings.HasPrefix(name, "callback") {
			seenCallback = true
		} else if seenCallback {
			t.Fatalf("ProcessRequest field %q comes after a callback field: run make reference", name)
		}
	}
}
