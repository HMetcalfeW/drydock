// Command crdschemas turns CustomResourceDefinition manifests into the JSON schemas kubeconform
// reads, one file per served version, named <group>/<lowercase kind>_<version>.json. It is run by
// hack/crd-schemas.sh; the output is committed under install/crd-schemas.
//
// With -core it instead strips the descriptions from published core Kubernetes schemas, which
// hack/crd-schemas.sh downloads and commits under install/core-schemas.
//
// The conversion follows what kubeconform's own openapi2jsonschema.py does, plus a strict mode:
// every object that lists properties rejects unknown ones, unless the CRD marks it
// x-kubernetes-preserve-unknown-fields. Kubernetes prunes only along properties, items and
// additionalProperties, so objects inside allOf, anyOf, oneOf and not stay open, and so do their
// descendants. Descriptions are dropped to keep the files small.
//
// Not enforced: the CEL rules in x-kubernetes-validations, x-kubernetes-map-type and
// x-kubernetes-list-type other than "set" (mapped to uniqueItems), which JSON Schema cannot express.
// The API server still applies them at install; this lint does not.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

const draft07 = "http://json-schema.org/draft-07/schema#"

// coreDraft is the $schema of every published core schema.
const coreDraft = "http://json-schema.org/schema#"

var docSplit = regexp.MustCompile(`(?m)^---[ \t]*$`)

func main() {
	out := flag.String("out", "", "directory to write schemas into")
	kinds := flag.String("kinds", "", "comma-separated group/Kind list to keep; empty keeps every kind")
	core := flag.Bool("core", false, "strip the descriptions from core Kubernetes schemas instead of converting CRDs")
	flag.Parse()
	if *out == "" || flag.NArg() == 0 || *core && *kinds != "" {
		fmt.Fprintln(os.Stderr, "usage: crdschemas -out DIR [-kinds group/Kind,...] CRD.yaml...")
		fmt.Fprintln(os.Stderr, "       crdschemas -core -out DIR SCHEMA.json...")
		os.Exit(2)
	}
	var err error
	if *core {
		err = stripCore(*out, flag.Args())
	} else {
		err = run(*out, parseKinds(*kinds), flag.Args())
	}
	if err != nil {
		log.Printf("func=main: %v", err)
		os.Exit(1)
	}
}

func parseKinds(list string) map[string]bool {
	if list == "" {
		return nil
	}
	want := map[string]bool{}
	for _, k := range strings.Split(list, ",") {
		want[strings.TrimSpace(k)] = true
	}
	return want
}

// run fails when a wanted group/Kind is defined by no input, so a typo or a renamed kind cannot
// silently drop a schema.
func run(out string, want map[string]bool, files []string) error {
	written := 0
	found := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // paths come from the generator script
		if err != nil {
			return err
		}
		n, err := convertStream(data, out, want, found)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		written += n
	}
	if written == 0 {
		return errors.New("no CustomResourceDefinition schema written")
	}
	for k := range want {
		if !found[k] {
			return fmt.Errorf("no CRD defines %s", k)
		}
	}
	return nil
}

func convertStream(data []byte, out string, want, found map[string]bool) (int, error) {
	count := 0
	for _, doc := range docSplit.Split(string(data), -1) {
		var crd crd
		if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
			return count, err
		}
		if crd.Kind != "CustomResourceDefinition" {
			continue
		}
		key := crd.Spec.Group + "/" + crd.Spec.Names.Kind
		if want != nil && !want[key] {
			continue
		}
		found[key] = true
		n, err := writeCRD(crd, out)
		if err != nil {
			return count, err
		}
		count += n
	}
	return count, nil
}

type crd struct {
	Kind string `json:"kind"`
	Spec struct {
		Group string `json:"group"`
		Names struct {
			Kind string `json:"kind"`
		} `json:"names"`
		Versions []struct {
			Name   string `json:"name"`
			Served bool   `json:"served"`
			Schema struct {
				OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

func writeCRD(c crd, out string) (int, error) {
	count := 0
	for _, v := range c.Spec.Versions {
		if !v.Served || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		schema := convert(v.Schema.OpenAPIV3Schema, true)
		schema["$schema"] = draft07
		body, err := marshal(schema)
		if err != nil {
			return count, err
		}
		name := strings.ToLower(c.Spec.Names.Kind) + "_" + v.Name + ".json"
		path := filepath.Join(out, c.Spec.Group, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return count, err
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// stripCore writes each core Kubernetes schema of files, as published by yannh/kubernetes-json-schema,
// into out under its own name without its descriptions. Nothing else changes, so what the schema
// accepts and rejects does not either. A schema that strip cannot vouch for fails.
func stripCore(out string, files []string) error {
	if err := os.MkdirAll(out, 0o750); err != nil {
		return err
	}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // paths come from the generator script
		if err != nil {
			return err
		}
		body, err := stripDocument(data)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := os.WriteFile(filepath.Join(out, filepath.Base(f)), body, 0o600); err != nil { //nolint:gosec // a base name under -out, both from the generator script
			return err
		}
	}
	return nil
}

// stripDocument fails on anything that is not one object schema with properties: an empty object, say,
// would accept every document.
func stripDocument(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // keep numeric bounds exactly as published
	var schema map[string]any
	if err := dec.Decode(&schema); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the schema")
	}
	if len(asMap(schema["properties"])) == 0 {
		return nil, errors.New("not an object schema with properties")
	}
	stripped, err := strip(schema, "")
	if err != nil {
		return nil, err
	}
	return marshal(stripped)
}

// plainKeywords are the keywords of the committed core schemas whose values hold no schema. They are copied
// as they are, so what looks like a keyword inside an enum value is data.
var plainKeywords = map[string]bool{
	"enum": true, "format": true, "required": true, "type": true,
	"x-kubernetes-group-version-kind": true, "x-kubernetes-list-map-keys": true, "x-kubernetes-list-type": true,
	"x-kubernetes-map-type": true, "x-kubernetes-patch-merge-key": true, "x-kubernetes-patch-strategy": true,
	"x-kubernetes-unions": true,
}

// strip copies the schema found at path without its description annotations. It knows only the keywords the
// committed core schemas use and refuses any other by name: one copied without a look inside could hold a
// $ref, which kubeconform would resolve from another file or the network, as it might another $schema. A value that is not of its
// keyword's shape is an error too, never an empty schema that accepts more.
func strip(node any, path string) (any, error) {
	if b, ok := node.(bool); ok {
		return b, nil // as in additionalProperties: false
	}
	in, ok := node.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a schema", path)
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		at := path + "/" + k
		var err error
		switch {
		case k == "description":
			continue
		case k == "$schema":
			if v != coreDraft {
				err = fmt.Errorf("%s: %v is not %s", at, v, coreDraft)
			}
			out[k] = v
		case k == "properties":
			out[k], err = stripNamed(v, at)
		case k == "oneOf":
			out[k], err = stripList(v, at)
		case k == "items" || k == "additionalProperties":
			out[k], err = strip(v, at)
		case plainKeywords[k]:
			out[k] = v
		default:
			err = fmt.Errorf("%s: unsupported keyword", at)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func stripNamed(node any, path string) (map[string]any, error) {
	in, ok := node.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not an object", path)
	}
	out := make(map[string]any, len(in))
	for name, sub := range in {
		s, err := strip(sub, path+"/"+name)
		if err != nil {
			return nil, err
		}
		out[name] = s
	}
	return out, nil
}

func stripList(node any, path string) ([]any, error) {
	in, ok := node.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a list", path)
	}
	out := make([]any, 0, len(in))
	for i, sub := range in {
		s, err := strip(sub, path+"/"+strconv.Itoa(i))
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// marshal encodes with sorted keys (encoding/json sorts map keys) and a trailing newline.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var schemaLists = map[string]bool{"allOf": true, "anyOf": true, "oneOf": true}

// convert returns a JSON Schema copy of an OpenAPI v3 structural schema node. closed is false for a
// node inside a combinator or not, where an object must not reject unknown fields.
func convert(in map[string]any, closed bool) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		switch {
		case k == "description" || k == "example" || strings.HasPrefix(k, "x-kubernetes-"):
			// Dropped; the x-kubernetes flags that matter are read from in below.
		case k == "properties":
			props := map[string]any{}
			for name, sub := range asMap(v) {
				props[name] = convert(asMap(sub), closed)
			}
			out[k] = props
		case k == "items" || k == "additionalProperties" && isMap(v):
			out[k] = convert(asMap(v), closed)
		case k == "not":
			out[k] = convert(asMap(v), false)
		case schemaLists[k]:
			list := []any{}
			for _, sub := range asSlice(v) {
				list = append(list, convert(asMap(sub), false))
			}
			out[k] = list
		default:
			out[k] = v
		}
	}
	if b, _ := in["x-kubernetes-int-or-string"].(bool); b {
		out["anyOf"] = []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}}
	}
	if in["x-kubernetes-list-type"] == "set" {
		out["uniqueItems"] = true
	}
	if b, _ := in["nullable"].(bool); b {
		delete(out, "nullable")
		if t, ok := out["type"].(string); ok {
			out["type"] = []any{t, "null"}
		}
	}
	if _, hasProps := out["properties"]; hasProps && closed {
		_, hasAP := in["additionalProperties"]
		open, _ := in["x-kubernetes-preserve-unknown-fields"].(bool)
		if !hasAP && !open {
			out["additionalProperties"] = false
		}
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func isMap(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}
