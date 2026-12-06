package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCRDs = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.dev
spec:
  group: example.dev
  names:
    kind: Widget
  versions:
  - name: v1
    served: true
    schema:
      openAPIV3Schema:
        type: object
        description: dropped
        properties:
          metadata:
            type: object
          description:
            type: string
          spec:
            type: object
            properties:
              port:
                x-kubernetes-int-or-string: true
              note:
                type: string
                nullable: true
              labels:
                type: object
                additionalProperties:
                  type: string
              free:
                type: object
                x-kubernetes-preserve-unknown-fields: true
                properties:
                  known:
                    type: string
              list:
                type: array
                items:
                  type: object
                  properties:
                    name:
                      type: string
  - name: v0
    served: false
    schema:
      openAPIV3Schema:
        type: object
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-a-crd
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gadgets.example.dev
spec:
  group: example.dev
  names:
    kind: Gadget
  versions:
  - name: v1
    served: true
    schema:
      openAPIV3Schema:
        type: object
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: sprockets.example.dev
spec:
  group: example.dev
  names:
    kind: Sprocket
  versions:
  - name: v1
    served: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              addr:
                type: object
                properties:
                  type:
                    type: string
                  value:
                    type: string
                oneOf:
                - type: object
                  properties:
                    type:
                      enum: [Hostname]
                    value:
                      type: object
                      properties:
                        inner:
                          type: string
                allOf:
                - type: object
                  properties:
                    type:
                      type: string
                anyOf:
                - type: object
                  properties:
                    value:
                      type: string
                not:
                  type: object
                  properties:
                    value:
                      type: string
              tags:
                type: array
                x-kubernetes-list-type: set
                items:
                  type: string
              names:
                type: array
                x-kubernetes-list-type: atomic
                items:
                  type: string
`

func writeCRDs(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "crds.yaml")
	require.NoError(t, os.WriteFile(path, []byte(testCRDs), 0o600))
	return path
}

func readSchema(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test temp dir
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}

func at(t *testing.T, m map[string]any, keys ...string) map[string]any {
	t.Helper()
	for _, k := range keys {
		next, ok := m[k].(map[string]any)
		require.True(t, ok, "no object at %q", k)
		m = next
	}
	return m
}

func TestRunConvertsStrictly(t *testing.T) {
	out := t.TempDir()
	require.NoError(t, run(out, nil, []string{writeCRDs(t)}))

	root := readSchema(t, filepath.Join(out, "example.dev", "widget_v1.json"))
	assert.Equal(t, draft07, root["$schema"])
	assert.NotContains(t, root, "description", "descriptions are dropped")
	assert.Equal(t, false, root["additionalProperties"], "the root rejects unknown fields")
	assert.Contains(t, at(t, root, "properties"), "description", "a field named description survives")

	spec := at(t, root, "properties", "spec")
	assert.Equal(t, false, spec["additionalProperties"])
	props := at(t, spec, "properties")
	assert.Equal(t, []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}}, props["port"].(map[string]any)["anyOf"])
	assert.Equal(t, []any{"string", "null"}, at(t, props, "note")["type"])
	assert.NotContains(t, at(t, props, "note"), "nullable")
	assert.NotContains(t, at(t, root, "properties", "metadata"), "additionalProperties", "metadata lists no properties")
	assert.Equal(t, map[string]any{"type": "string"}, at(t, props, "labels")["additionalProperties"], "a typed map stays")
	assert.NotContains(t, at(t, props, "free"), "additionalProperties", "preserve-unknown-fields stays open")
	assert.Equal(t, false, at(t, props, "list", "items")["additionalProperties"])

	assert.NoFileExists(t, filepath.Join(out, "example.dev", "widget_v0.json"), "an unserved version is skipped")
	assert.FileExists(t, filepath.Join(out, "example.dev", "gadget_v1.json"))
}

func TestRunKindFilter(t *testing.T) {
	out := t.TempDir()
	require.NoError(t, run(out, parseKinds("example.dev/Widget"), []string{writeCRDs(t)}))
	assert.FileExists(t, filepath.Join(out, "example.dev", "widget_v1.json"))
	assert.NoFileExists(t, filepath.Join(out, "example.dev", "gadget_v1.json"))
}

func TestRunErrors(t *testing.T) {
	good := writeCRDs(t)
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	require.NoError(t, os.WriteFile(empty, []byte("kind: ConfigMap\n"), 0o600))
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(bad, []byte("kind: [unclosed\n"), 0o600))

	tests := []struct {
		name    string
		want    map[string]bool
		files   []string
		wantErr string
	}{
		{name: "kind that no CRD defines", want: parseKinds("example.dev/Widget,example.dev/Nope"), files: []string{good}, wantErr: "no CRD defines example.dev/Nope"},
		{name: "no CRD in the input", files: []string{empty}, wantErr: "no CustomResourceDefinition"},
		{name: "unreadable file", files: []string{filepath.Join(t.TempDir(), "missing.yaml")}, wantErr: "no such file"},
		{name: "invalid YAML", files: []string{bad}, wantErr: "bad.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := run(t.TempDir(), tc.want, tc.files)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestParseKinds(t *testing.T) {
	assert.Nil(t, parseKinds(""))
	assert.Equal(t, map[string]bool{"a/B": true, "c/D": true}, parseKinds("a/B, c/D"))
}

func TestCombinatorsStayOpen(t *testing.T) {
	out := t.TempDir()
	require.NoError(t, run(out, parseKinds("example.dev/Sprocket"), []string{writeCRDs(t)}))
	root := readSchema(t, filepath.Join(out, "example.dev", "sprocket_v1.json"))
	assert.Equal(t, false, root["additionalProperties"], "the root is reached by properties and closed")

	spec := at(t, root, "properties", "spec")
	assert.Equal(t, false, spec["additionalProperties"])
	addr := at(t, spec, "properties", "addr")
	assert.Equal(t, false, addr["additionalProperties"], "addr is reached by properties and closed")

	for _, kw := range []string{"oneOf", "allOf", "anyOf"} {
		branch := addr[kw].([]any)[0].(map[string]any)
		assert.NotContains(t, branch, "additionalProperties", "%s branch stays open", kw)
	}
	inner := at(t, addr["oneOf"].([]any)[0].(map[string]any), "properties", "value")
	assert.NotContains(t, inner, "additionalProperties", "descendants of a branch stay open")
	assert.NotContains(t, at(t, addr, "not"), "additionalProperties", "a not branch is left unchanged")
}

func TestListTypeSet(t *testing.T) {
	out := t.TempDir()
	require.NoError(t, run(out, parseKinds("example.dev/Sprocket"), []string{writeCRDs(t)}))
	props := at(t, readSchema(t, filepath.Join(out, "example.dev", "sprocket_v1.json")), "properties", "spec", "properties")
	assert.Equal(t, true, at(t, props, "tags")["uniqueItems"])
	assert.NotContains(t, at(t, props, "names"), "uniqueItems", "only list-type set is unique")
}
