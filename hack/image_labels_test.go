package hack_test

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ociLabel       = "org.opencontainers.image."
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
		})
	}
}
