package charts_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	privateRepo    = "example-org/private-repo"
	privateURL     = "https://github.com/" + privateRepo
	privateSecret  = "github-read-example" //nolint:gosec // the name of a Secret, not a credential
	secondCallerNo = "private repositories need per-caller identity before a second caller is admitted"
)

// oneCaller overrides the two subjects of the orchestration fixture with one, which a list needs.
func oneCaller() []string {
	return []string{"--set-json", `orchestration.allowedSubjects=["system:serviceaccount:kagent:reviewer-a"]`}
}

// privateList returns the arguments that set orchestration.privateRepositories to value, written as JSON.
func privateList(t *testing.T, value any) []string {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return []string{"--set-json", "orchestration.privateRepositories=" + string(data)}
}

// entries is a list of n distinct repositories.
func entries(n int) map[string]any {
	list := map[string]any{}
	for i := range n {
		list[fmt.Sprintf("example-org/private-repo-%d", i)] = object{"secretName": privateSecret}
	}
	return list
}

// privateReposExpression is the per-request policy's privateRepos variable.
func privateReposExpression(t *testing.T, docs []rendered) string {
	t.Helper()
	vars, ok := at(t, named(t, docs, "ValidatingAdmissionPolicy", perRequestPolicy), "spec", "variables").([]any)
	require.True(t, ok)
	for _, v := range vars {
		if entry, ok := v.(object); ok && str(entry, "name") == "privateRepos" {
			return str(entry, "expression")
		}
	}
	require.FailNow(t, "the per-request policy has no privateRepos variable")
	return ""
}

func TestPrivateRepositoriesRender(t *testing.T) {
	t.Parallel()
	// Clipped, so that each parallel subtest appends to a copy of its own.
	base := slices.Clip(append(orchestrationArgs(), oneCaller()...))
	for _, tc := range []struct {
		name string
		args []string
		want string // the object both readers get; "{}" also means no filter variable
	}{
		{"the default", nil, "{}"},
		// A release from before the value carries an orchestration key without it.
		{"a release without the value", []string{"--set", "orchestration.privateRepositories=null"}, "{}"},
		{"one repository", privateList(t, object{privateRepo: object{"secretName": privateSecret}}),
			`{"` + privateURL + `":"` + privateSecret + `"}`},
		{"two repositories, sorted and matched byte for byte", privateList(t, object{
			"example-org/private-repo":  object{"secretName": "github-read-example"}, //nolint:gosec // the name of a Secret, not a credential
			"Example-Org/Private.Other": object{"secretName": "github-read.other"},   //nolint:gosec // the name of a Secret, not a credential
		}), `{"https://github.com/Example-Org/Private.Other":"github-read.other","` + privateURL + `":"` + privateSecret + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, append(base, tc.args...)...))
			assert.Equal(t, tc.want, privateReposExpression(t, docs))
			value, set := envOf(t, docs)["DRYDOCK_PRIVATE_REPOSITORIES"]
			assert.Equal(t, tc.want != "{}", set)
			if set {
				assert.Equal(t, tc.want, value, "the filter and the policy read one object")
			}
			assert.Empty(t, ofKind(docs, "Secret"), "the chart never creates the Secret")
			assert.Len(t, docs, len(parseDocs(t, renderOK(t, base...))), "a list adds no object")
		})
	}

	t.Run("the policy renders the list while orchestration is off", func(t *testing.T) {
		t.Parallel()
		args := append(privateList(t, object{privateRepo: object{"secretName": privateSecret}}), "--set", "orchestration.enabled=false")
		docs := parseDocs(t, renderOK(t, append(base, args...)...))
		assert.JSONEq(t, `{"`+privateURL+`":"`+privateSecret+`"}`, privateReposExpression(t, docs))
	})

	for _, tc := range []struct {
		name string
		list map[string]any
	}{
		{"32 entries", entries(32)},
		{"an owner of 39 characters and a repository of 100", object{strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100): object{"secretName": privateSecret}}},
		{"a repository with .git inside", object{"example-org/a.github.io": object{"secretName": privateSecret}}},
		{"a Secret name of 253 characters", object{privateRepo: object{"secretName": strings.Repeat("s", 253)}}},
	} {
		t.Run(tc.name+" is admitted", func(t *testing.T) {
			t.Parallel()
			env := envOf(t, parseDocs(t, renderOK(t, append(base, privateList(t, tc.list)...)...)))
			var got map[string]string
			require.NoError(t, json.Unmarshal([]byte(env["DRYDOCK_PRIVATE_REPOSITORIES"]), &got))
			assert.Len(t, got, len(tc.list))
		})
	}
}

func TestPrivateRepositoriesNeedOneCaller(t *testing.T) {
	t.Parallel()
	list := privateList(t, object{privateRepo: object{"secretName": privateSecret}})
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"two callers", nil},
		{"two callers while orchestration is off", []string{"--set", "orchestration.enabled=false"}},
		{"two callers with the schema skipped", []string{"--skip-schema-validation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(append(orchestrationArgs(), list...), tc.args...)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, secondCallerNo)
		})
	}
	t.Run("two callers without a list render", func(t *testing.T) {
		t.Parallel()
		renderOK(t, orchestrationArgs()...)
	})
	t.Run("one caller with a list renders", func(t *testing.T) {
		t.Parallel()
		renderOK(t, append(append(orchestrationArgs(), list...), oneCaller()...)...)
	})
}

func TestPrivateRepositoriesFailClosed(t *testing.T) {
	t.Parallel()
	named := func(key string) any { return object{key: object{"secretName": privateSecret}} }
	secret := func(name any) any { return object{privateRepo: object{"secretName": name}} }
	// Helm reports a refused key under an unrelated path, so a key case is told by its own message.
	const key, entry = "invalid propertyName", "/orchestration/privateRepositories"
	cases := []struct {
		name string
		list any
		// schema is what the schema's refusal says.
		schema string
		// template says the template refuses it too, so --skip-schema-validation changes nothing.
		template bool
	}{
		{"a single quote", named("example-org/private'repo"), key, true},
		{"a double quote", named(`example-org/private"repo`), key, true},
		{"a space", named("example-org/private repo"), key, true},
		{"a backslash", named(`example-org/private\repo`), key, true},
		{"a newline", named("example-org/private-repo\n"), key, true},
		{"a URL", named(privateURL), key, true},
		{"a .git suffix", named(privateRepo + ".git"), key, true},
		{"a third path segment", named(privateRepo + "/tree"), key, true},
		{"no owner", named("private-repo"), key, true},
		{"an empty repository", named("example-org/"), key, true},
		{"a path traversal", named("example-org/.."), key, true},
		{"an owner that starts with a hyphen", named("-example/private-repo"), key, true},
		{"an owner of 40 characters", named(strings.Repeat("o", 40) + "/r"), key, true},
		{"a repository of 101 characters", named("o/" + strings.Repeat("r", 101)), key, true},
		{"an upper-case Secret name", secret("GitHub-Read"), entry, true},
		{"a Secret name with a quote", secret("a'b"), entry, true},
		{"a Secret name with a namespace", secret("other/github-read-example"), entry, true},
		{"a Secret name of 254 characters", secret(strings.Repeat("s", 254)), entry, true},
		{"an empty Secret name", secret(""), entry, true},
		{"a Secret name that is a number", secret(5), entry, true},
		{"no secretName", object{privateRepo: object{}}, entry, true},
		{"an entry that is a text", object{privateRepo: privateSecret}, entry, true},
		{"an entry set to null", object{privateRepo: nil}, entry, true},
		{"an extra key in an entry", object{privateRepo: object{"secretName": privateSecret, "token": "synthetic"}}, entry, false},
		{"33 entries", entries(33), "maxProperties", false},
	}
	base := append(orchestrationArgs(), oneCaller()...)
	for _, tc := range cases {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			args := append(append([]string{}, base...), privateList(t, tc.list)...)
			res := helmTemplate(t, args...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.schema)
			if !tc.template {
				return
			}
			res = helmTemplate(t, append(args, "--skip-schema-validation")...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "orchestration.privateRepositories: ")
		})
	}
	for _, args := range [][]string{nil, {"--skip-schema-validation"}} {
		t.Run(strings.Join(append([]string{"a list that is not a map is refused"}, args...), " "), func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(append(append([]string{}, base...), privateList(t, []string{privateRepo})...), args...)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
		})
	}
}
