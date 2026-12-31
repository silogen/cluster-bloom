package runtime

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every value bloom holds reaches ansible-playbook in one JSON file, which
// ansible-playbook reads with its YAML loader. The file has to survive *both*
// parsers and come back unchanged.
//
// The old implementation formatted strings with fmt and no escaping, so a value
// containing a quote produced invalid JSON and a multi-line value had its
// newlines folded into spaces. RKE2_EXTRA_CONFIG and CILIUM_HELM_VALUES are
// both multi-line by design, which is how that stayed hidden: the failure was
// silent config loss, not a crash.
func TestAnsibleVarsSurviveBothParsers(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value any
	}{
		{"bool", "FIRST_NODE", true},
		{"plain string", "DOMAIN", "cluster.example.com"},
		{"string with a double quote", "RKE2_EXTRA_CONFIG", `node-label: "role=gpu"`},
		{"string with a backslash", "TLS_KEY", `C:\certs\key.pem`},
		{"multi-line string", "RKE2_EXTRA_CONFIG", "node-taint:\n  - \"a=b:NoExecute\"\nkubelet-arg: x\n"},
		{"string with an ampersand", "CLUSTERFORGE_REPO", "https://example.com/r?a=1&b=2"},
		{"empty map", "CILIUM_HELM_VALUES", map[string]any{}},
		{"nested map", "CILIUM_HELM_VALUES", map[string]any{
			"hubble": map[string]any{
				"enabled": true,
				"relay":   map[string]any{"enabled": true},
			},
		}},
		{"string that looks like a bool", "CLUSTERFORGE_RELEASE", "no"},
		{"string that looks like a number", "GPU_DRIVER_VERSION", "31.40"},
		{"template", "SERVER_IP", "{{ ansible_default_ipv4.address }}"},
		{"list", "DNS_SERVERS", []any{"8.8.8.8", "1.1.1.1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, _, err := ansibleVars(map[string]any{tt.key: tt.value}, nil, "/bloom", "v1")
			if err != nil {
				t.Fatalf("ansibleVars: %v", err)
			}

			for parser, unmarshal := range map[string]func([]byte, any) error{
				"json": json.Unmarshal,
				"yaml": func(b []byte, v any) error { return yaml.Unmarshal(b, v) },
			} {
				var got map[string]any
				if err := unmarshal(data, &got); err != nil {
					t.Errorf("%s cannot parse %q: %v", parser, data, err)
					continue
				}
				want := map[string]any{tt.key: tt.value}
				if !reflect.DeepEqual(normalize(t, got), normalize(t, want)) {
					t.Errorf("%s round-trip changed the value\n got: %#v\nwant: %#v", parser, got, want)
				}
			}
		})
	}
}

// normalize runs a value through the JSON encoder and back so that the YAML and
// JSON parsers' differing numeric types (int vs float64) do not make a
// value-preserving round-trip look like a failure.
func normalize(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	return out
}

func TestAnsibleVarsKeepsConfigOutOfTheArguments(t *testing.T) {
	config := map[string]any{"JOIN_TOKEN": "join-secret", "DOCKERHUB_TOKEN": "hub-secret"}

	data, args, err := ansibleVars(config, nil, "/bloom", "v1")
	if err != nil {
		t.Fatalf("ansibleVars: %v", err)
	}

	for _, secret := range []string{"join-secret", "hub-secret"} {
		if strings.Contains(strings.Join(args, " "), secret) {
			t.Errorf("the arguments contain %q", secret)
		}
	}
	for _, secret := range []string{"join-secret", "hub-secret"} {
		if !strings.Contains(string(data), secret) {
			t.Errorf("the variables file does not contain %q", secret)
		}
	}
	if len(config) != 2 {
		t.Errorf("ansibleVars changed the config of the caller: %v", config)
	}
}

// ansible-playbook uses the last -e that sets a variable.
func TestAnsibleVarsPrecedence(t *testing.T) {
	config := map[string]any{"DOMAIN": "example.com", "bloom_run_id": "run-1"}
	extraVars := []string{"DOMAIN=other.example.com", "bloom_run_id=override"}

	_, args, err := ansibleVars(config, extraVars, `/work "dir"`, "v1")
	if err != nil {
		t.Fatalf("ansibleVars: %v", err)
	}

	want := []string{
		"-e", "@/root/.ssh/" + varsFileName,
		"-e", "DOMAIN=other.example.com",
		"-e", "bloom_run_id=override",
		"-e", `{"BLOOM_DIR":"/work \"dir\"","BLOOM_VERSION":"v1","bloom_run_id":"run-1"}`,
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("arguments = %q\nwant %q", args, want)
	}
}
