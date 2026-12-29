package charts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The mock image is a value, so a cluster that pulls from a registry can name its own copy by digest. The default
// is the image make image-load puts into kind, which is never pulled, so it keeps imagePullPolicy Never.
func TestMockImage(t *testing.T) {
	t.Parallel()

	const devImage = "drydock/mock-llm:dev"
	digest := strings.Repeat("0123456789abcdef", 4)
	pinned := "ghcr.io/example/mock-llm@sha256:" + digest
	withPort := "registry.test:5000/team/mock-llm@sha256:" + digest

	mockContainer := func(t *testing.T, stdout string) object {
		t.Helper()
		deployment := named(t, parseDocs(t, stdout), "Deployment", "mock-llm")
		container, ok := at(t, deployment, "spec", "template", "spec", "containers", 0).(object)
		require.True(t, ok)
		return container
	}

	positive := []struct {
		name, values, image, pull string
	}{
		{"the defaults", "providers: {}\n", devImage, "Never"},
		{"the default written out", "mock:\n  image: " + devImage + "\n", devImage, "Never"},
		{"an empty mock object", "mock: {}\n", devImage, "Never"},
		{"mock set to null", "mock: null\n", devImage, "Never"},
		{"mock.image set to null", "mock:\n  image: null\n", devImage, "Never"},
		{"a digest reference", "mock:\n  image: " + pinned + "\n", pinned, "IfNotPresent"},
		{"a digest reference on a registry with a port", "mock:\n  image: " + withPort + "\n", withPort, "IfNotPresent"},
	}
	for _, tt := range positive {
		for _, skip := range []bool{false, true} {
			name := tt.name
			args := []string{"-f", valuesFile(t, tt.values)}
			if skip {
				name += " with the schema skipped"
				args = append(args, "--skip-schema-validation")
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				stdout := renderOK(t, args...)
				container := mockContainer(t, stdout)
				assert.Equal(t, tt.image, container["image"])
				assert.Equal(t, tt.pull, container["imagePullPolicy"])
				// The line is unquoted, as it was before the image was a value.
				assert.Contains(t, stdout, "          image: "+tt.image+"\n          imagePullPolicy: "+tt.pull+"\n")
			})
		}
	}

	// Each is refused by the schema, which names the key it stopped at, and by the template when the schema is
	// skipped, with the template's own message.
	refused := []struct {
		name, values, schemaAt, templateValue string
	}{
		{"a latest tag", "mock:\n  image: drydock/mock-llm:latest\n", "/mock/image", `"drydock/mock-llm:latest"`},
		{"a commit tag", "mock:\n  image: ghcr.io/example/mock-llm:sha-abc\n", "/mock/image", `"ghcr.io/example/mock-llm:sha-abc"`},
		{"a digest of 63 characters", "mock:\n  image: ghcr.io/example/mock-llm@sha256:" + digest[:63] + "\n", "/mock/image", digest[:63]},
		{"an uppercase digest", "mock:\n  image: ghcr.io/example/mock-llm@sha256:" + strings.ToUpper(digest) + "\n", "/mock/image", strings.ToUpper(digest)},
		{"an uppercase repository", "mock:\n  image: ghcr.io/Example/mock-llm@sha256:" + digest + "\n", "/mock/image", "Example/mock-llm@sha256:"},
		{"a reference with a space", "mock:\n  image: \"ghcr.io/example/mock llm@sha256:" + digest + "\"\n", "/mock/image", "mock llm@sha256:"},
		{"the empty string", "mock:\n  image: \"\"\n", "/mock/image", `""`},
		{"a number", "mock:\n  image: 5\n", "/mock/image", `"5"`},
	}
	for _, tt := range refused {
		t.Run("the schema refuses "+tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.schemaAt)
			assert.NotContains(t, res.stderr, "mock.image:", "the schema stops it before the template")
		})
		t.Run("the template refuses "+tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tt.values), "--skip-schema-validation")
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, "mock.image: ")
			assert.Contains(t, res.stderr, tt.templateValue)
			assert.Contains(t, res.stderr, "must be drydock/mock-llm:dev or a reference pinned by sha256 digest")
		})
	}

	// The template restates the schema's rule for a render that skips the schema, so both hold one pattern.
	t.Run("the template's pattern is the schema's", func(t *testing.T) {
		t.Parallel()
		pattern, ok := at(t, loadSchema(t), "properties", "mock", "properties", "image", "pattern").(string)
		require.True(t, ok)
		helpers, err := os.ReadFile(filepath.Join(chartDir, "templates", "_helpers.tpl"))
		require.NoError(t, err)
		calls := regexp.MustCompile(`regexMatch ".*" \$image`).FindAllString(string(helpers), -1)
		assert.Contains(t, calls, "regexMatch "+strconv.Quote(pattern)+" $image")
	})

	t.Run("the schema refuses an unknown key", func(t *testing.T) {
		t.Parallel()
		res := helmTemplate(t, "-f", valuesFile(t, "mock:\n  tag: dev\n"))
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		assert.Contains(t, res.stderr, "/mock")
		assert.Contains(t, res.stderr, "'tag'")
	})

	t.Run("a tag is not checked by the template while no model is served by the mock", func(t *testing.T) {
		t.Parallel()
		stdout := renderOK(t, "-f", overlay("anthropic"), "--skip-schema-validation", "--set-string", "mock.image=x:latest")
		assert.NotContains(t, stdout, "x:latest")
		for _, doc := range ofKind(parseDocs(t, stdout), "Deployment") {
			assert.NotEqual(t, "mock-llm", str(doc.obj, "metadata", "name"))
		}
	})
}
