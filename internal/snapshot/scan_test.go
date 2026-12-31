package snapshot

import (
	"bufio"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every token here is put together at run time, so that no scanner takes this file for a leak.
var fill = strings.Repeat("a1B2", 20)

func awsID() string { return "AK" + "IA" + "ABCDEFGHIJKLMNOP" }

// example ends the way the published sample IDs do.
func example(prefix string) string { return prefix + "IOSFODNN7" + "EXAMPLE" }

var secrets = []struct{ name, rule, value string }{
	{"PEM private key", "private-key", "-----BEGIN " + "RSA PRIVATE" + " KEY-----"},
	{"OpenSSH private key", "private-key", "-----BEGIN " + "OPENSSH PRIVATE" + " KEY-----"},
	{"PGP private key", "private-key", "-----BEGIN " + "PGP PRIVATE" + " KEY BLOCK-----"},
	{"AWS access key ID", "aws-access-key-id", awsID()},
	{"AWS temporary key ID", "aws-access-key-id", "AS" + "IA" + "ABCDEFGHIJKLMNOP"},
	{"GitHub classic token", "github-token", "gh" + "p_" + fill[:36]},
	{"GitHub server token", "github-token", "gh" + "s_" + fill[:36]},
	{"GitHub fine-grained token", "github-token", "github" + "_pat_" + fill[:22] + "_" + fill[:59]},
	{"Anthropic key", "anthropic-key", "sk-" + "ant-api03-" + fill[:40]},
	{"OpenRouter key", "openrouter-key", "sk-" + "or-v1-" + fill[:64]},
	{"OpenAI project key", "openai-key", "sk-" + "proj-" + fill[:48]},
	{"OpenAI legacy key", "openai-key", "sk-" + fill[:48]},
	{"Slack bot token", "slack-token", "xo" + "xb-1234567890-" + fill[:24]},
	{"Slack app token", "slack-token", "xa" + "pp-1-A0123456789-0123456789012-" + fill[:64]},
	{"Stripe live key", "stripe-key", "sk_" + "live_" + fill[:24]},
	{"Stripe restricted key", "stripe-key", "rk_" + "test_" + fill[:24]},
	{"Google API key", "google-api-key", "AI" + "za" + fill[:35]},
	{"Google client secret", "google-api-key", "GOC" + "SPX-" + fill[:28]},
	{"GitLab token", "gitlab-token", "gl" + "pat-" + fill[:20]},
	{"GitLab token with - and _", "gitlab-token", "gl" + "pat-" + fill[:9] + "-_" + fill[:9]},
	{"GitLab routable token", "gitlab-token", "gl" + "pat-" + fill[:36] + ".01." + fill[:9]},
}

func scanText(t *testing.T, text string) []Hit {
	t.Helper()
	var hits []Hit
	require.NoError(t, scanStream(strings.NewReader(text), contentRules, func(rule string, line int) {
		hits = append(hits, Hit{Rule: rule, Line: line})
	}))
	return hits
}

func TestScanRules(t *testing.T) {
	t.Parallel()
	for _, tc := range secrets {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, []Hit{{Rule: tc.rule, Line: 3}}, scanText(t, "one\ntwo\nkey=\""+tc.value+"\"\nfour\n"))
		})
		t.Run(tc.name+" in a binary file", func(t *testing.T) {
			assert.Equal(t, []Hit{{Rule: tc.rule, Line: 1}}, scanText(t, "\x00\xff\x7f"+"\x00"+tc.value+"\x00\xfe"))
		})
	}
	for _, tc := range []struct{ name, text string }{
		{"a public key", "-----BEGIN " + "PUBLIC KEY-----"},
		{"the words alone", "keep your PRIVATE KEY safe; ghp_ and sk- and AIza prefixes"},
		{"a short GitHub token", "gh" + "p_" + fill[:35]},
		{"a key ID inside a word", "XAK" + "IAABCDEFGHIJKLMNOP"},
		{"a longer word that starts like a key ID", awsID() + "Q"},
		{"the published example ID", example("AK" + "IA")},
		{"a temporary example ID", example("AS" + "IA")},
		{"a bearer token prefix", "AB" + "IA" + "ABCDEFGHIJKLMNOP"},
		{"a context credential prefix", "AC" + "CA" + "ABCDEFGHIJKLMNOP"},
		{"sk- inside a word", "task-" + fill[:48]},
		{"a short sk- value", "sk-" + fill[:40]},
		{"a Stripe publishable key", "pk_" + "live_" + fill[:24]},
		{"a short GitLab token", "gl" + "pat-" + fill[:19]},
		{"the GitLab prefix in prose", "a " + "gl" + "pat- token, or gl" + "pat-<your-token-here>"},
	} {
		t.Run(tc.name+" is not a hit", func(t *testing.T) {
			assert.Empty(t, scanText(t, tc.text))
		})
	}
}

func TestScanStreamAcrossReads(t *testing.T) {
	t.Parallel()
	token := "gh" + "p_" + fill[:36]
	first := scanOverlap + scanWindow
	for _, at := range []int{
		0, scanWindow - 1, scanWindow, scanWindow + 1, first - len(token), first - 20, first - 1, first,
		first + scanWindow - 20, first + 3*scanWindow - 7,
	} {
		text := "\n" + strings.Repeat(".", max(at-1, 0)) + token + strings.Repeat(".", 2*scanWindow)
		if at == 0 {
			text = token + "\n" + strings.Repeat(".", 2*scanWindow)
		}
		want := 2
		if at == 0 {
			want = 1
		}
		assert.Equal(t, []Hit{{Rule: "github-token", Line: want}}, scanText(t, text), "one line longer than a read, token at %d", at)
	}
	t.Run("line numbers hold over many windows", func(t *testing.T) {
		lines := strings.Repeat("0123456789\n", 40000)
		assert.Equal(t, []Hit{{Rule: "github-token", Line: 40001}, {Rule: "github-token", Line: 40003}},
			scanText(t, lines+token+" "+token+"\n\n"+token))
	})
	t.Run("a word cut at a window's start is still a word", func(t *testing.T) {
		assert.Empty(t, scanText(t, strings.Repeat(".", scanWindow-1)+"X"+awsID()+strings.Repeat(".", scanWindow)))
	})
	t.Run("a key ID that ends where a read does", func(t *testing.T) {
		before := strings.Repeat(".", first-len(awsID()))
		assert.Empty(t, scanText(t, before+awsID()+"Q"+strings.Repeat(".", scanWindow)), "the word goes on")
		for _, after := range []string{"", ".", " more"} {
			assert.Equal(t, []Hit{{Rule: "aws-access-key-id", Line: 1}}, scanText(t, before+awsID()+after), after)
		}
	})
	t.Run("short reads", func(t *testing.T) {
		var n int
		require.NoError(t, scanStream(iotest.OneByteReader(strings.NewReader(token)), contentRules, func(string, int) { n++ }))
		assert.Equal(t, 1, n)
	})
	t.Run("a read error is not a clean scan", func(t *testing.T) {
		err := scanStream(iotest.ErrReader(errors.New("broken")), contentRules, func(string, int) {})
		assert.ErrorContains(t, err, "broken")
	})
}

func TestScanBatchFailsClosed(t *testing.T) {
	t.Parallel()
	oid := strings.Repeat("a", 40)
	for _, tc := range []struct{ name, answer string }{
		{"no answer", ""},
		{"a missing object", oid + " missing\n"},
		{"another object", strings.Repeat("b", 40) + " blob 1\nx\n"},
		{"not a blob", oid + " tree 1\nx\n"},
		{"a bad size", oid + " blob x\n"},
		{"a short blob", oid + " blob 10\nx"},
		{"no newline after the blob", oid + " blob 1\nx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := scanBatch(bufio.NewReader(strings.NewReader(tc.answer)), []string{oid}, map[string][]string{oid: {"f"}}, nil, &hitList{})
			assert.Error(t, err)
		})
	}
}

func TestTake_SecretHits(t *testing.T) {
	t.Parallel()
	token := "gh" + "p_" + fill[:36]
	npm := "//registry.npmjs.org/:_auth" + "Token=abc\n"
	long := strings.Repeat("z", 1<<20) + token
	root := folder(t, map[string]string{
		".env": "A=1\n", "cfg/.env.local": "A=1\n", ".env.example": "A=\n", ".netrc": "x\n", "keys/id_rsa": "x\n",
		".env.sample": "A=\n", "cfg/.env.Template": "A=\n", ".env.dist": "A=\n" + token,
		"id_ed25519": "x\n", "cert.P12": "x\n", "cert.pfx": "x\n", "id_rsa.pub": "x\n",
		".npmrc": "registry=x\n" + npm, "web/.npmrc": "registry=x\n", "notes-on-npm": npm,
		"a.txt": "one\n" + token + "\n", "copy.txt": "one\n" + token + "\n", "long": long,
		"ignored/.env": token, ".gitignore": "ignored/\n",
	})
	s := take(t, root)
	assert.Equal(t, []Hit{
		{"env-file", ".env", 0},
		{"github-token", ".env.dist", 2},
		{"netrc-file", ".netrc", 0},
		{"npmrc-auth-token", ".npmrc", 2},
		{"github-token", "a.txt", 2},
		{"pkcs12-file", "cert.P12", 0},
		{"pkcs12-file", "cert.pfx", 0},
		{"env-file", "cfg/.env.local", 0},
		{"github-token", "copy.txt", 2},
		{"ssh-key-file", "id_ed25519", 0},
		{"ssh-key-file", "keys/id_rsa", 0},
		{"github-token", "long", 1},
	}, s.Hits)
	assert.Equal(t, 12, s.HitCount)
	got := s.Summary()
	assert.Contains(t, got, "secret scan: 12 hits")
	assert.Contains(t, got, "  github-token  \"a.txt\"  line 2\n")
	assert.Contains(t, got, "  env-file  \".env\"  line 0 (the file name)\n")
	assert.True(t, strings.HasSuffix(got, "\nremove each secret, or leave the file out with --exclude PATH (it is then not reviewed)\n"))
	assert.NotContains(t, got, token[:8], "neither the value nor part of it")
	assert.NotContains(t, got, "\ncommit ", "a snapshot with a hit offers nothing to send")
}

func TestNameRule(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		".git-credentials": "git-credentials-file", "home/.Git-Credentials": "git-credentials-file",
		".pgpass": "pgpass-file", "a/b/.pgpass": "pgpass-file",
		".pypirc": "pypirc-file", ".PyPIrc": "pypirc-file",
		".dockercfg": "dockercfg-file", "ci/.dockercfg": "dockercfg-file",
		"git-credentials": "", ".git-credentials.md": "", ".gitconfig": "", "pgpass": "", ".pgpass.example": "",
		"pypirc": "", ".pypirc.template": "", "dockercfg": "", "a.dockercfg": "",
		// Its content decides.
		".docker/config.json": "",
		// Known misses, which the documentation names.
		"prod.env": "",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, nameRule(name))
		})
	}
}

func TestTake_DockerConfig(t *testing.T) {
	t.Parallel()
	entry := func(body string) string { return "{\n\t\"auths\": {\n\t\t\"registry.invalid\": " + body + "\n\t}\n}\n" }
	login := entry(`{"auth": "dXNlcjpwYXNz"}`)
	large := func(content string) string { return content + strings.Repeat(" ", maxConfigJSON) }
	for _, tc := range []struct {
		name, file, content string
		line                int // 0 is no hit
	}{
		{"a stored login", ".docker/config.json", login, 2},
		{"in a folder that is itself .docker", "config.json", login, 2},
		{"nested, in other letters", "ci/.Docker/Config.JSON", login, 2},
		{"in a directory of any name", "a/b/config.json", login, 2},
		{"keys in other letters", "config.json", `{"Auths": {"r": {"Auth": "x"}}}`, 1},
		{"key and value on two lines", "config.json", entry("{\"auth\":\n\"x\"}"), 2},
		{"a password", "config.json", entry(`{"username": "u", "password": "p"}`), 2},
		{"an identity token", "config.json", entry(`{"identitytoken": "t"}`), 2},
		{"a registry token", "config.json", entry(`{"registrytoken": "t"}`), 2},
		{"beside a value of another type", "config.json", `{"auths": {"a": true, "b": {"auth": 1, "password": "p"}}}`, 1},
		{"a password outside auths", "config.json", `{"db": {"password": "p"}, "auth": "basic", "auths": {}}`, 0},
		{"no auths", ".docker/config.json", `{"password": "p"}`, 0},
		{"empty auths", "config.json", `{"auths": {}, "credsStore": "desktop"}`, 0},
		{"an entry that a credential store keeps", ".docker/config.json", entry("{}"), 0},
		{"an empty value", "config.json", entry(`{"auth": ""}`), 0},
		{"auths that is not an object", "config.json", `{"auths": ["auth", "password"]}`, 0},
		{"another file name", ".docker/daemon.json", login, 0},
		{"not JSON, in .docker", ".docker/config.json", "// mine\n" + login, 4},
		{"not JSON, elsewhere", "app/config.json", "// mine\n" + login, 0},
		{"too large to parse, in .docker", ".docker/config.json", large(login), 3},
		// A known miss, which the documentation names.
		{"too large to parse, elsewhere", "config.json", large(login), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []Hit
			if tc.line > 0 {
				want = []Hit{{"docker-config-auth", tc.file, tc.line}}
			}
			assert.Equal(t, want, take(t, folder(t, map[string]string{tc.file: tc.content})).Hits)
		})
	}
	t.Run("a snapshot of the .docker directory", func(t *testing.T) {
		root := folder(t, map[string]string{".docker/config.json": login})
		assert.Equal(t, []Hit{{"docker-config-auth", "config.json", 2}}, take(t, filepath.Join(root, ".docker")).Hits)
	})
	// One blob at several paths.
	t.Run("the rule follows the name, not the content", func(t *testing.T) {
		both := login + "_auth" + "Token=abc\n"
		s := take(t, folder(t, map[string]string{".docker/config.json": both, ".npmrc": both, "readme": both, "config.json": login, "a.json": login}))
		assert.Equal(t, []Hit{{"docker-config-auth", ".docker/config.json", 3}, {"npmrc-auth-token", ".npmrc", 6}, {"docker-config-auth", "config.json", 2}}, s.Hits)
	})
}

// The two blobs with one npm line: the rule follows the name, not the content.
func TestTake_NpmrcRuleFollowsTheName(t *testing.T) {
	t.Parallel()
	npm := "_auth" + "Token=abc\n"
	s := take(t, folder(t, map[string]string{".npmrc": npm, "readme": npm}))
	assert.Equal(t, []Hit{{"npmrc-auth-token", ".npmrc", 1}}, s.Hits)
}

func TestTake_HitsAreBounded(t *testing.T) {
	t.Parallel()
	token := "gh" + "p_" + fill[:36] + "\n"
	npm := "_auth" + "Token=abc\n"
	const lines, many = 100_000, 60
	root := folder(t, map[string]string{
		"z/.npmrc": strings.Repeat(npm, lines), "b": strings.Repeat(token, many), "c": strings.Repeat(token, many),
		"zz/.netrc": "x\n", "a.env": "x", ".env": "x",
	})
	s := take(t, root)
	assert.Equal(t, lines+2*many+2, s.HitCount, "the count is of every hit")
	require.Len(t, s.Hits, listed)
	assert.LessOrEqual(t, cap(s.Hits), 2*listed, "nothing more is held")
	// The first in print order, whatever order they were found in: the name hit, then "b" from its first line.
	want := []Hit{{"env-file", ".env", 0}}
	for line := 1; len(want) < listed; line++ {
		want = append(want, Hit{"github-token", "b", line})
	}
	assert.Equal(t, want, s.Hits)
	got := s.Summary()
	assert.Contains(t, got, "secret scan: "+strconv.Itoa(s.HitCount)+" hits\n")
	assert.Contains(t, got, "  github-token  \"b\"  line 49\n  and "+strconv.Itoa(s.HitCount-listed)+" more\n")
}

func TestHitList_KeepsTheFirstInPrintOrder(t *testing.T) {
	t.Parallel()
	var l hitList
	for i := 3 * listed; i > 0; i-- {
		l.add(Hit{"r", "f", i})
	}
	assert.Equal(t, 3*listed, l.total)
	require.Len(t, l.first, listed)
	assert.Equal(t, 1, l.first[0].Line)
	assert.Equal(t, listed, l.first[listed-1].Line)
	assert.LessOrEqual(t, cap(l.first), 2*listed)
}

// A rule reports a line once, however many matches and reads the line spans.
func TestScanStream_OnceForEachRuleAndLine(t *testing.T) {
	t.Parallel()
	token := " gh" + "p_" + fill[:36]
	long := strings.Repeat(strings.Repeat("z", 1000)+token, 300)
	key := " -----BEGIN " + "RSA PRIVATE" + " KEY"
	text := long + key + "\n" + token + token + "\n\n" + long + "\n" + token
	var got []string
	require.NoError(t, scanStream(strings.NewReader(text), contentRules, func(rule string, line int) {
		got = append(got, rule+" "+strconv.Itoa(line))
	}))
	assert.ElementsMatch(t, []string{"private-key 1", "github-token 1", "github-token 2", "github-token 4", "github-token 5"}, got)
}

func TestTake_CredentialNames(t *testing.T) {
	t.Parallel()
	stopped := map[string]string{ //nolint:gosec // file names and rule names, not credentials
		"infra/terraform.tfstate": "terraform-state-file", "infra/Terraform.TFSTATE.backup": "terraform-state-file",
		"infra/prod.tfvars": "terraform-vars-file", "infra/PROD.TFVARS.JSON": "terraform-vars-file",
		"keys/a.ppk": "keystore-file", "keys/STORE.JKS": "keystore-file", "app/debug.keystore": "keystore-file",
		"vault.kdbx":        "keystore-file",
		"home/.vault-token": "credential-file", "home/.ENVRC": "credential-file", "web/.htpasswd": "credential-file",
		"cloud/credentials.json": "credential-file", "cloud/Service-Account.json": "credential-file",
		"home/.config/hub":   "credential-file",
		"cluster/KubeConfig": "kubeconfig-file",
		"home/.ssh/id_ecdsa": "ssh-key-file", "home/ID_ED25519_SK": "ssh-key-file",
		"home/_netrc": "netrc-file",
	}
	passed := []string{
		"tfstate.md", "envrc.txt", "secrets/notes.md", "secrets/app.yaml", ".aws/readme.md", "ca.pem", "server.key",
		"ssh/id_ecdsa.pub", "pkg/kubeconfig/loader.go", "a.ppk.d/notes.md", ".env.example", ".env.sample",
		".env.template", ".env.dist", "certs/ca.b64",
	}
	certificate := "-----BEGIN " + "CERTIFICATE-----\n" + fill + "\n-----END " + "CERTIFICATE-----\n"
	files := map[string]string{}
	var want []Hit
	for name, rule := range stopped {
		files[name] = "x\n"
		want = append(want, Hit{rule, name, 0})
	}
	for _, name := range passed {
		files[name] = "x\n"
	}
	files["ca.pem"] = certificate
	files["certs/ca.b64"] = base64.StdEncoding.EncodeToString([]byte(certificate))
	slices.SortFunc(want, compareHits)
	s := take(t, folder(t, files))
	assert.Equal(t, want, s.Hits)
	assert.Equal(t, len(want), s.HitCount)
}

func TestTake_PrivateKeys(t *testing.T) {
	t.Parallel()
	header := "-----BEGIN " + "PRIVATE KEY-----"
	certificate := "-----BEGIN " + "CERTIFICATE-----\n" + fill + "\n-----END " + "CERTIFICATE-----\n"
	encode := func(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
	key := encode(header + "\n" + fill + "\n")
	wrapped := "  " + key[:20] + "\n  " + key[20:40] + "\n  " + key[40:] + "\n"
	for _, tc := range []struct {
		name, file, content string
		line                int // 0 is no hit
	}{
		{"base64 in a kubeconfig", "admin.conf", "users:\n- user:\n    client-key-data: " + key + "\n", 3},
		{"base64 in a Secret manifest", "deploy/tls-secret.yaml", "kind: Secret\ndata:\n  tls.crt: " + encode(certificate) + "\n  tls.key: " + key + "\n", 4},
		{"wrapped base64", "deploy/values.yaml", "key: |\n" + wrapped, 2},
		{"base64 of a certificate and then a key", "bundle.txt", encode(certificate + header + "\n" + fill), 1},
		{"base64 in a binary file", "blob.bin", "\x00\xff\n\x00" + key + "\x00\xfe", 2},
		{"base64 far into a file", "long.txt", strings.Repeat("0123456789\n", 40000) + "k: " + key, 40001},
		{"base64 wrapped across two reads", "split.txt", strings.Repeat(".", scanOverlap+scanWindow-30) + "\n" + wrapped, 2},
		{"escaped newlines in JSON", "account.json", "{\n  \"private_key\": \"" + header + `\n` + fill + `\n"` + "\n}\n", 2},
		{"a PGP secret block in a string", "key.py", "K = '-----BEGIN PGP " + "SECRET KEY BLOCK-----" + `\n\n` + fill + "'\n", 1},
		{"a header with lower-case words in a string", "key.js", `k = "-----BEGIN my_` + "PRIVATE KEY-----" + `\n` + fill + `"`, 1},
		{"a header that lost its closing dashes", "cut.txt", "-----BEGIN " + "RSA PRIVATE" + " KEY", 1},
		{"a public certificate", "ca.pem", certificate, 0},
		{"base64 of a certificate", "tls.yaml", "tls.crt: " + encode(certificate+certificate) + "\n", 0},
		{"base64 of a public key", "pub.yaml", "k: " + encode("-----BEGIN "+"PUBLIC KEY-----\n"+fill), 0},
		{"a certificate in a JSON string", "ca.json", `{"ca": "-----BEGIN CERTIFICATE-----\n` + fill + `"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := take(t, folder(t, map[string]string{tc.file: tc.content}))
			var want []Hit
			if tc.line > 0 {
				want = []Hit{{"private-key", tc.file, tc.line}}
			}
			assert.Equal(t, want, s.Hits)
			assert.Equal(t, len(want), s.HitCount)
			got := s.Summary()
			assert.NotContains(t, got, key[:16], "neither the value nor part of it")
			assert.NotContains(t, got, fill[:16])
		})
	}
	t.Run("one value at two paths", func(t *testing.T) {
		s := take(t, folder(t, map[string]string{"a.yaml": key, "b/c.yaml": key}))
		assert.Equal(t, []Hit{{"private-key", "a.yaml", 1}, {"private-key", "b/c.yaml", 1}}, s.Hits)
	})
}

// A line with a header and a key in base64 is one hit, whichever of the two is read first.
func TestScanBlob_OnceForEachLine(t *testing.T) {
	t.Parallel()
	header := "-----BEGIN " + "PRIVATE KEY-----"
	certificate := "-----BEGIN " + "CERTIFICATE-----\n" + fill + "\n"
	key := base64.StdEncoding.EncodeToString([]byte(header + "\n" + fill + "\n"))
	token := "gh" + "p_" + fill[:36]
	// A value of several windows, with a key at its start.
	long := base64.StdEncoding.EncodeToString([]byte(header + "\n" + strings.Repeat(certificate, 3000)))
	require.Greater(t, len(long), 3*scanWindow)
	both := header + ` "` + key + `"`
	lines := func(n int) []int {
		var all []int
		for i := range n {
			all = append(all, i+1)
		}
		return all
	}
	for _, tc := range []struct {
		name, text string
		keys       []int
		tokens     int
	}{
		{name: "a header, then base64", text: both, keys: []int{1}},
		{name: "base64, then a header", text: key + " " + header, keys: []int{1}},
		{name: "two of each on one line", text: both + " " + both, keys: []int{1}},
		{name: "each on a line of its own", text: header + "\n" + key + "\n" + header, keys: []int{1, 2, 3}},
		{name: "another rule on the line", text: both + " " + token, keys: []int{1}, tokens: 1},
		{name: "many lines of both", text: strings.Repeat(both+"\n", 20_000), keys: lines(20_000)},
		{name: "many lines of both, base64 first", text: strings.Repeat(key+" "+header+"\n", 20_000), keys: lines(20_000)},
		{name: "many lines of each", text: strings.Repeat(header+"\n"+key+"\n", 10_000), keys: lines(20_000)},
		{name: "a header in front of a value of several windows", text: header + " " + long + "\n", keys: []int{1}},
		{name: "a header behind a value of several windows", text: long + " " + header + "\n", keys: []int{1}},
		{name: "headers on both sides of one", text: "x\n" + header + " " + long + " " + header + "\n" + header, keys: []int{2, 3}},
		{name: "a header before spacing of several windows", text: header + " " + key[:20] + strings.Repeat(" ", 3*scanWindow) + key[20:], keys: []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var keys []int
			tokens := 0
			require.NoError(t, scanBlob(strings.NewReader(tc.text), contentRules, func(rule string, line int) {
				if rule == "private-key" {
					keys = append(keys, line)
				} else {
					tokens++
				}
			}))
			slices.Sort(keys)
			assert.Equal(t, tc.keys, keys)
			assert.Equal(t, tc.tokens, tokens)
		})
	}
	t.Run("a read error is not a clean scan", func(t *testing.T) {
		err := scanBlob(iotest.ErrReader(errors.New("broken")), contentRules, func(string, int) {})
		assert.ErrorContains(t, err, "broken")
	})
}

// The hits are counted and ordered as if only one of the two had found each line.
func TestTake_PrivateKeyOfBothKinds(t *testing.T) {
	t.Parallel()
	header := "-----BEGIN " + "PRIVATE KEY-----"
	key := base64.StdEncoding.EncodeToString([]byte(header + "\n" + fill + "\n"))
	content := "x\n" + header + " " + key + "\n" + key + "\n" + header + "\n" + key + " " + header + "\n"
	s := take(t, folder(t, map[string]string{"a": content, "b": content}))
	var want []Hit
	for _, name := range []string{"a", "b"} {
		for line := 2; line <= 5; line++ {
			want = append(want, Hit{"private-key", name, line})
		}
	}
	assert.Equal(t, want, s.Hits)
	assert.Equal(t, len(want), s.HitCount)
}

func TestLinesOnce(t *testing.T) {
	t.Parallel()
	var once linesOnce
	for line := 1; line <= 1000; line++ {
		require.True(t, once.first(plainKeys, line))
		require.False(t, once.first(encodedKeys, line))
		once.passed(plainKeys, line+1)
		once.passed(encodedKeys, line+1)
		require.Empty(t, once.held[plainKeys], "what neither source can name again is not held")
		require.Empty(t, once.held[encodedKeys])
	}
	require.True(t, once.first(encodedKeys, 2000))
	require.True(t, once.first(encodedKeys, 2001))
	once.passed(plainKeys, 2001)
	assert.Equal(t, []int{2001}, once.held[encodedKeys], "a line that may still come from the other is held")
	assert.False(t, once.first(plainKeys, 2001))
}
