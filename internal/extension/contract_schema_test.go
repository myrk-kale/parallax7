package extension

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestContractSchema(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	schemaBytes, err := os.ReadFile("../../docs/wasm-contract.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schemaDoc any
	if err := json.Unmarshal(schemaBytes, &schemaDoc); err != nil {
		t.Fatal(err)
	}
	if err := compiler.AddResource("contract.json", schemaDoc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("contract.json")
	if err != nil {
		t.Fatal(err)
	}
	for hook := range hookExports {
		raw, err := json.Marshal(Input{Contract: ContractVersion, Hook: hook, ID: "test", Route: "openai"})
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err != nil {
			t.Errorf("hook %s: %v", hook, err)
		}
	}
	for _, sample := range []string{
		`{"contract":1,"hook":"onMessage","id":"x","route":"openai","message":{"direction":"response","framing":"sse","seq":1,"data":{"text":"hi"},"sse":{"event":"delta"}}}`,
		`{"op":"respond","status":403,"headers":{"Content-Type":["application/json"]},"body":{"json":{"error":{"message":"blocked"}}}}`,
		`{"op":"continue"}`,
	} {
		var doc any
		if err := json.Unmarshal([]byte(sample), &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err != nil {
			t.Errorf("schema rejected %s: %v", sample, err)
		}
	}
	for _, sample := range []string{`{"op":"unknown"}`, `{"contract":2,"hook":"onRequest","id":"x","route":"openai"}`, `{"op":"replace","body":{"text":"a","base64":"YQ=="}}`} {
		var doc any
		if err := json.Unmarshal([]byte(sample), &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err == nil {
			t.Errorf("schema accepted invalid envelope %s", sample)
		}
	}
}
