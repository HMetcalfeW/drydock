package hack_test

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ociLabel       = "org.opencontainers.image."
	ociCreated     = ociLabel + "created"
	ociSourceValue = "https://github.com/HMetcalfeW/drydock"
)

// labelPair matches one key="value" or key=value of a LABEL instruction.
var labelPair = regexp.MustCompile(`^\s*([A-Za-z0-9._-]+)=("[^"\\]*"|[^\s"'\\]+)`)

// dockerInstructions returns the instructions of a Dockerfile, comment lines dropped and continuation
// lines joined.
func dockerInstructions(file string) []string {
	var out []string
	var pending strings.Builder
	for line := range strings.Lines(file) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		head, continued := strings.CutSuffix(line, `\`)
		pending.WriteString(head)
		if continued {
			continue
		}
		out = append(out, pending.String())
		pending.Reset()
	}
	if pending.Len() > 0 {
		out = append(out, pending.String())
	}
	return out
}

// finalStageLabels returns the labels that the last stage of a Dockerfile sets. It refuses a repeated key
// and any LABEL form it cannot read, so that nothing passes unread.
func finalStageLabels(file string) (map[string]string, error) {
	labels := map[string]string{}
	stages := 0
	for _, instruction := range dockerInstructions(file) {
		fields := strings.Fields(instruction)
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			stages++
			labels = map[string]string{}
		case "LABEL":
			rest := strings.TrimSpace(instruction[len(fields[0]):])
			for rest != "" {
				pair := labelPair.FindStringSubmatch(rest)
				if pair == nil {
					return nil, fmt.Errorf("unreadable LABEL: %q", rest)
				}
				if _, dup := labels[pair[1]]; dup {
					return nil, fmt.Errorf("label %s is set twice", pair[1])
				}
				labels[pair[1]] = strings.Trim(pair[2], `"`)
				rest = strings.TrimSpace(rest[len(pair[0]):])
			}
		}
	}
	if stages == 0 {
		return nil, errors.New("no FROM line")
	}
	return labels, nil
}

func imageLabels(title, description string) map[string]string {
	return map[string]string{
		ociLabel + "source":      ociSourceValue,
		ociLabel + "title":       title,
		ociLabel + "description": description,
		ociLabel + "licenses":    "Apache-2.0",
	}
}

// TestImageLabels: the shipped stage of each published image carries the four static OCI labels and no
// other, and no created label, which would make two builds of one commit differ.
func TestImageLabels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path        string
		title       string
		description string
	}{
		{
			path: "Dockerfile", title: "mock-llm",
			description: "Mock model server that answers drydock test requests without calling a paid model.",
		},
		{
			path: "images/orchestration-filter/Dockerfile", title: "orchestration-filter",
			description: "Token-reviewing filter that guards the kagent controller for drydock orchestration clients.",
		},
		{
			path: "images/snapshot-store/Dockerfile", title: "snapshot-store",
			description: "Short-lived store of one-commit Git snapshots that sandboxed drydock agents clone read-only.",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()
			labels, err := finalStageLabels(readRepoFile(t, strings.Split(tc.path, "/")...))
			require.NoError(t, err)
			assert.Equal(t, imageLabels(tc.title, tc.description), labels)
			assert.NotContains(t, labels, ociCreated)
		})
	}
}

// TestImageLabelsReader: the reader behind TestImageLabels sees every way a Dockerfile can get the labels
// wrong, so the check above cannot pass without reading them.
func TestImageLabelsReader(t *testing.T) {
	t.Parallel()
	want := imageLabels("x", "One sentence.")
	const build = "FROM golang AS build\nRUN true\nFROM base\n"
	good := []string{
		`LABEL org.opencontainers.image.source="` + ociSourceValue + `" \`,
		`      org.opencontainers.image.title="x" \`,
		`      org.opencontainers.image.description="One sentence." \`,
		`      org.opencontainers.image.licenses="Apache-2.0"`,
	}
	block := strings.Join(good, "\n") + "\n"
	with := func(key, value string) map[string]string {
		m := maps.Clone(want)
		m[key] = value
		return m
	}
	without := func(key string) map[string]string {
		m := maps.Clone(want)
		delete(m, key)
		return m
	}
	for _, tc := range []struct {
		name    string
		file    string
		labels  map[string]string
		wantErr string
	}{
		{name: "the four labels", file: build + block, labels: want},
		{name: "a comment inside the continuation", file: build + good[0] + "\n# why\n" + strings.Join(good[1:], "\n"), labels: want},
		{name: "no labels", file: build, labels: map[string]string{}},
		{name: "labels only in the build stage", file: "FROM golang AS build\n" + block + "FROM base\n", labels: map[string]string{}},
		{name: "a commented-out label", file: build + "# " + good[3], labels: map[string]string{}},
		{name: "one missing", file: build + strings.Join(good[:3], "\n"), labels: without(ociLabel + "licenses")},
		{name: "a wrong value", file: build + strings.Replace(block, "Apache-2.0", "MIT", 1), labels: with(ociLabel+"licenses", "MIT")},
		{name: "a created label", file: build + block + "label " + ociCreated + "=2026-01-01", labels: with(ociCreated, "2026-01-01")},
		{name: "set twice", file: build + block + `LABEL org.opencontainers.image.title="y"`, wantErr: "is set twice"},
		{name: "the space form", file: build + "LABEL org.opencontainers.image.created today", wantErr: "unreadable LABEL"},
		{name: "no FROM", file: block, wantErr: "no FROM line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			labels, err := finalStageLabels(tc.file)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.labels, labels)
		})
	}
}
