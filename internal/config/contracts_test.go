package config

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Catch field loss/unknown nested fields between the schema-validated example
// and the Go contract. This does not pretend to test an unimplemented YAML loader.
func TestExampleRoundTripsWithoutFieldLoss(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var before, after any
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("Go configuration contract loses fields or inserts undeclared fields")
	}
}
