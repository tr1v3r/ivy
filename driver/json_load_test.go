package driver_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tr1v3r/ivy/driver"
)

// Regression #37: encoding/json accepts null for a struct without populating it.
func TestJSONProcessorLoad(t *testing.T) {
	for name, input := range map[string]string{
		"null":        "null",
		"padded_null": " \t\nnull\r ",
	} {
		t.Run(name, func(t *testing.T) {
			var op driver.JSONProcessor
			if err := op.Load([]byte(input)); err == nil || !strings.Contains(err.Error(), "null") {
				t.Errorf("Load(%q) error = %v, want an error about null", input, err)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		input string
		want  driver.JSONProcessor
	}{
		{"empty_object", `{}`, driver.JSONProcessor{}},
		{"fields", `{"path":"/a","type":"set","json_path":"n","value":"NDI=","author":"null"}`,
			driver.JSONProcessor{P: "/a", T: "set", JSONPath: "n", V: []byte("42"), A: "null"}},
		{"null_field", `{"type":"delete","value":null}`, driver.JSONProcessor{T: "delete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var op driver.JSONProcessor
			if err := op.Load([]byte(tc.input)); err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !reflect.DeepEqual(op, tc.want) {
				t.Errorf("Load() got %+v, want %+v", op, tc.want)
			}
		})
	}

	for name, input := range map[string]string{"malformed": "{bad", "empty": "", "invalid_space": "\vnull"} {
		t.Run(name, func(t *testing.T) {
			var op driver.JSONProcessor
			var syntaxErr *json.SyntaxError
			if err := op.Load([]byte(input)); !errors.As(err, &syntaxErr) {
				t.Errorf("Load(%q) error = %v, want a JSON syntax error", input, err)
			}
		})
	}
}

func TestJSONDriverUnmarshal(t *testing.T) {
	d := driver.NewJSONDriver()
	for name, input := range map[string]string{
		"null_slot":     `[null]`,
		"trailing_null": `[{"type":"delete","json_path":"n"},null]`,
	} {
		t.Run(name, func(t *testing.T) {
			ops, err := d.Unmarshal([]byte(input))
			if err == nil || ops != nil {
				t.Errorf("Unmarshal(%s) returned %d processors, err = %v; want nil and an error", input, len(ops), err)
			}
		})
	}

	t.Run("empty_array", func(t *testing.T) {
		if ops, err := d.Unmarshal([]byte(`[]`)); err != nil || len(ops) != 0 {
			t.Errorf("Unmarshal([]) returned %d processors, err = %v; want none and no error", len(ops), err)
		}
	})
}
