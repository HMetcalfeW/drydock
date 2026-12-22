package charts_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
)

// reportExample is a run of consecutive example lines of a prompt that replies in JSON Lines.
var reportExample = regexp.MustCompile(`(?m)^\{"type":.*(?:\n\{"type":.*)*`)

// reportContract is what a prompt that replies in JSON Lines must hold: a coverage line, one line per
// finding and an end line.
type reportContract struct {
	// phrases are the contract phrases of the prompt, whitespace-normalised; forbidden are phrases it
	// must not hold.
	phrases, forbidden []string
	// coverageLists are the array keys of the coverage line, in order; summary, a string, follows them.
	coverageLists []string
	findingKeys   []string
	// enums are the values a finding key may take, in the order its bullet lists them.
	enums map[string][]string
}

// violations lists how the prompt differs from its contract: the phrases it must and must not hold,
// and one JSON Lines example, in the documented order, that matches the bullets that follow it.
func (c reportContract) violations(prompt string) []string {
	var bad []string
	normalised := strings.Join(strings.Fields(prompt), " ")
	for _, phrase := range c.phrases {
		if !strings.Contains(normalised, phrase) {
			bad = append(bad, "missing phrase "+phrase)
		}
	}
	for _, phrase := range c.forbidden {
		if strings.Contains(normalised, phrase) {
			bad = append(bad, "forbidden phrase "+phrase)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(c.enums)) {
		bullet := strings.Join(strings.Fields(bulletRe(key).FindString(prompt)), " ")
		if !strings.Contains(bullet, enumPhrase(c.enums[key])) {
			bad = append(bad, fmt.Sprintf("the %s bullet lacks %q", key, enumPhrase(c.enums[key])))
		}
	}

	examples := reportExample.FindAllString(prompt, -1)
	if len(examples) != 1 {
		return append(bad, fmt.Sprintf("%d JSON Lines examples, want 1", len(examples)))
	}
	bad = append(bad, c.exampleViolations(strings.Split(examples[0], "\n"))...)

	var documented []string
	_, rest, _ := strings.Cut(prompt, examples[0])
	for _, m := range keyBullet.FindAllStringSubmatch(rest, -1) {
		documented = append(documented, m[1])
	}
	if want := slices.Concat(c.coverageLists, []string{"summary"}, c.findingKeys); !slices.Equal(documented, want) {
		bad = append(bad, fmt.Sprintf("keys documented after the example are %v, want %v", documented, want))
	}
	return bad
}

// exampleViolations lists what is wrong in the example's lines: each must parse alone and hold its
// type's keys in the documented order, they must run coverage, findings, end, and the end line must count
// the finding lines.
func (c reportContract) exampleViolations(lines []string) []string {
	var bad, types []string
	findings, count := 0, any(nil)
	for _, line := range lines {
		var item map[string]any
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			bad = append(bad, "an example line does not parse: "+err.Error())
			continue
		}
		kind, _ := item["type"].(string)
		types = append(types, kind)

		var want []string
		switch kind {
		case "coverage":
			want = slices.Concat([]string{"type"}, c.coverageLists, []string{"summary"})
			for _, key := range c.coverageLists {
				if list, ok := item[key].([]any); !ok || len(list) == 0 {
					bad = append(bad, fmt.Sprintf("example coverage %s is not a non-empty array", key))
				}
			}
			if _, ok := item["summary"].(string); !ok {
				bad = append(bad, "example coverage summary is not a string")
			}
		case "finding":
			findings++
			want = append([]string{"type"}, c.findingKeys...)
			for _, key := range slices.Sorted(maps.Keys(c.enums)) {
				if value, _ := item[key].(string); !slices.Contains(c.enums[key], value) {
					bad = append(bad, fmt.Sprintf("example %s is %q, want one of %v", key, value, c.enums[key]))
				}
			}
			if slices.Contains(c.findingKeys, "line") {
				if n, ok := item["line"].(float64); !ok || n < 1 || n != math.Trunc(n) {
					bad = append(bad, fmt.Sprintf("example line is %v, want a positive integer", item["line"]))
				}
			}
		case "end":
			want = []string{"type", "findings"}
			count = item["findings"]
		}
		orders, err := exampleKeyOrders(`{"lines":[`+line+`]}`, "lines")
		if err != nil || len(orders) != 1 {
			bad = append(bad, "an example line's key order cannot be read")
		} else if !slices.Equal(orders[0], want) {
			bad = append(bad, fmt.Sprintf("example %s keys %v, want %v", kind, orders[0], want))
		}
	}

	order := []string{"coverage"}
	for range findings {
		order = append(order, "finding")
	}
	order = append(order, "end")
	if findings == 0 || !slices.Equal(types, order) {
		bad = append(bad, fmt.Sprintf("example line types %v, want coverage, findings, end", types))
	}
	if count != float64(findings) {
		bad = append(bad, fmt.Sprintf("the end line counts %v, the example has %d finding lines", count, findings))
	}
	return bad
}
