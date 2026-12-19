// Package outputschema compiles, validates, digests, and compares JSON Schemas
// without filesystem or network I/O.
package outputschema

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// MinBytes is the byte floor that sits beside the chart schema's minLength of 3 for
	// outputSchemaJSON. No 3-byte input is a non-empty JSON object (the smallest, {"":0}, is 6 bytes);
	// compileObjectSchema rejects an empty one.
	MinBytes = 3
	// MaxBytes is the maximum byte length of an inline outputSchemaJSON value.
	MaxBytes = 32768

	outputSchemaURI = "mem://drydock/output-schema.json"
	valuesSchemaURI = "mem://drydock/values.schema.json"
)

var (
	// ErrInvalidSchema indicates that the input is not a valid bounded inline JSON Schema object.
	ErrInvalidSchema = errors.New("invalid output schema")
	// ErrExternalRef indicates that the schema referenced an external or disallowed URI.
	ErrExternalRef = errors.New("external schema reference is not allowed")
	// ErrValidation indicates that a JSON value failed validation against the compiled schema.
	ErrValidation = errors.New("value does not conform to output schema")
)

// Compile parses and compiles a bounded inline output schema hermetically.
// Filesystem and network loaders are disabled so any external or relative $ref
// or custom $schema fails compilation with ErrExternalRef without opening
// files or sockets. Returned errors never echo caller-supplied schema text or
// referenced URLs.
func Compile(raw []byte) (*jsonschema.Schema, error) {
	if len(raw) < MinBytes || len(raw) > MaxBytes {
		return nil, fmt.Errorf("output schema length %d out of bounds [%d, %d]: %w", len(raw), MinBytes, MaxBytes, ErrInvalidSchema)
	}
	return compileObjectSchema(raw, outputSchemaURI, "output schema")
}

// CompileValuesSchema compiles a Helm chart values.schema.json document
// hermetically with filesystem and network loaders disabled.
func CompileValuesSchema(raw []byte) (*jsonschema.Schema, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("values schema must not be empty: %w", ErrInvalidSchema)
	}
	return compileObjectSchema(raw, valuesSchemaURI, "values schema")
}

func compileObjectSchema(raw []byte, uri, label string) (*jsonschema.Schema, error) {
	doc, err := decodeSingleJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", label, ErrInvalidSchema)
	}
	obj, ok := doc.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil, fmt.Errorf("%s must be a non-empty JSON object: %w", label, ErrInvalidSchema)
	}
	c := jsonschema.NewCompiler()
	// Disable the default FileLoader so compilation never opens local files.
	c.UseLoader(nil)
	if err := c.AddResource(uri, obj); err != nil {
		return nil, fmt.Errorf("add %s resource: %w", label, ErrInvalidSchema)
	}
	sch, err := c.Compile(uri)
	if err != nil {
		var loadErr *jsonschema.LoadURLError
		if errors.As(err, &loadErr) {
			return nil, fmt.Errorf("compile %s: %w", label, ErrExternalRef)
		}
		return nil, fmt.Errorf("compile %s: %w", label, ErrInvalidSchema)
	}
	return sch, nil
}

// ValidateJSON decodes a single JSON value with number precision preserved and
// validates it against schema. Returned errors wrap ErrValidation and never
// echo input or schema contents.
func ValidateJSON(schema *jsonschema.Schema, raw []byte) error {
	if schema == nil {
		return errors.New("schema must not be nil")
	}
	v, err := decodeSingleJSON(raw)
	if err != nil {
		return fmt.Errorf("decode output JSON: %w", ErrValidation)
	}
	if err := schema.Validate(v); err != nil {
		return fmt.Errorf("validate output JSON: %w", ErrValidation)
	}
	return nil
}

// CanonicalSHA256 decodes a single JSON value without UseNumber (matching
// kagent v1.0.1's float64 JSON decode before canonicalization), re-encodes it
// with json.Marshal (compact, sorted object keys), and returns its lowercase
// hexadecimal SHA-256 digest. Semantically equal numeric literals such as 1,
// 1.0, and 1e0 therefore produce the same digest kagent emits in
// kagent.dev/a2a/output-schema-sha256.
func CanonicalSHA256(raw []byte) (string, error) {
	v, err := decodeSingleJSONFloat(raw)
	if err != nil {
		return "", fmt.Errorf("decode JSON for digest: %w", err)
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", errors.New("marshal canonical JSON failed")
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// EqualJSON reports whether a and b decode to structurally equal single JSON
// values while preserving exact json.Number lexical tokens (so 1 != 1.0,
// 1000000 != 1e+06, and 64-bit integer precision differences are detected).
func EqualJSON(a, b []byte) (bool, error) {
	va, err := decodeSingleJSON(a)
	if err != nil {
		return false, fmt.Errorf("decode first JSON value: %w", err)
	}
	vb, err := decodeSingleJSON(b)
	if err != nil {
		return false, fmt.Errorf("decode second JSON value: %w", err)
	}
	return equalValue(va, vb), nil
}

func decodeSingleJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("invalid JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return v, nil
}

func decodeSingleJSONFloat(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("invalid JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return v, nil
}

func equalValue(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && av.String() == bv.String()
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !equalValue(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, ae := range av {
			be, exists := bv[k]
			if !exists || !equalValue(ae, be) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
