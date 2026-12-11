package prreview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxResultBytes = 96 << 10
	maxFindings    = 50
	maxReasonBytes = 1024
)

// Finding identifies a problem anchored to one of the selected HEAD files.
type Finding struct {
	Severity  string `json:"severity"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Reasoning string `json:"reasoning"`
}

// Result is the strict JSON response accepted from the reviewer.
type Result struct {
	Base     string    `json:"base"`
	Head     string    `json:"head"`
	Findings []Finding `json:"findings"`
}

// Validate verifies that the reviewer output matches this snapshot and its anchor bounds.
func (s Snapshot) Validate(raw []byte) (Result, error) {
	if len(raw) > maxResultBytes {
		return Result{}, fmt.Errorf("review result exceeds %d bytes", maxResultBytes)
	}
	if !utf8.Valid(raw) {
		return Result{}, errors.New("review result must be UTF-8 JSON")
	}
	fields, err := exactObject(raw, []string{"base", "head", "findings"})
	if err != nil {
		return Result{}, fmt.Errorf("invalid review result: %w", err)
	}
	var findings []json.RawMessage
	if err := json.Unmarshal(fields["findings"], &findings); err != nil || findings == nil {
		return Result{}, errors.New("review result findings must be an array")
	}
	if len(findings) > maxFindings {
		return Result{}, fmt.Errorf("review result exceeds %d findings", maxFindings)
	}
	for i, finding := range findings {
		if _, err := exactObject(finding, []string{"severity", "path", "line", "reasoning"}); err != nil {
			return Result{}, fmt.Errorf("invalid finding %d: %w", i+1, err)
		}
	}
	var result Result
	if err := json.Unmarshal(raw, &result); err != nil {
		return Result{}, errors.New("review result fields have invalid types")
	}
	if err := s.validateResult(result); err != nil {
		return Result{}, err
	}
	return result, nil
}

func exactObject(raw []byte, keys []string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("expected one JSON object")
	}
	fields := make(map[string]json.RawMessage, len(keys))
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || !slices.Contains(keys, key) {
			return nil, errors.New("unexpected JSON field")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate JSON field")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errors.New("invalid JSON field value")
		}
		fields[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != len(keys) {
		return nil, errors.New("JSON object is incomplete or missing required fields")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after JSON object")
	}
	return fields, nil
}

func (s Snapshot) validateResult(result Result) error {
	if err := validateCommits(s.Base, s.Head); err != nil {
		return err
	}
	if result.Base != s.Base || result.Head != s.Head {
		return errors.New("review result commit SHAs do not match the submitted snapshot")
	}
	if result.Findings == nil || len(result.Findings) > maxFindings {
		return errors.New("review result findings must be a bounded array")
	}
	for i, finding := range result.Findings {
		if err := s.validateFinding(finding); err != nil {
			return fmt.Errorf("invalid finding %d: %w", i+1, err)
		}
	}
	return nil
}

func (s Snapshot) validateFinding(f Finding) error {
	switch f.Severity {
	case "high", "medium", "low":
	default:
		return errors.New("severity must be high, medium, or low")
	}
	if lines, ok := s.Paths[f.Path]; !ok || f.Line < 1 || f.Line > lines {
		return errors.New("anchor must be a selected path and valid HEAD line")
	}
	if len(f.Reasoning) > maxReasonBytes || strings.TrimSpace(f.Reasoning) == "" ||
		!plainText(f.Reasoning) || containsPrivateKey([]byte(f.Reasoning)) {
		return errors.New("reasoning must be nonempty bounded plain UTF-8 text")
	}
	return nil
}
