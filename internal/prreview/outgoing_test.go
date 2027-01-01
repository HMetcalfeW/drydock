package prreview

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The headers and the filler are joined at run time so that the tree holds no key-shaped literal.
const (
	testKeyHeader = "-----BEGIN " + "PRIVATE KEY-----"
	testKeyFiller = "NOTAKEYNOTAKEYNOTAKEYNOTAKEY"
)

var refusedCredentialPaths = []string{
	".envrc", ".git-credentials", ".pgpass", ".htpasswd", ".vault-token", ".terraformrc", "terraform.rc",
	"_netrc", ".boto", ".s3cfg", ".my.cnf", ".dockerconfigjson", "id_dsa", "id_ecdsa", "id_ecdsa_sk",
	"id_ed25519_sk", "secret.json", "secrets.json", "service-account.json", "service_account.json",
	"serviceaccount.json", "application_default_credentials.json", "client_secret.json",
	"credentials.tfrc.json", ".dockercfg", ".config/hub",
}

// These are refused by how the file name ends, so only the last path component counts.
var refusedCredentialSuffixes = []string{
	"store.jks", "debug.keystore", "vault.kdbx", "login.ppk", "prod.tfvars.json", "terraform.tfvars.json",
}

func TestOutgoingCredentialNamesAreRefused(t *testing.T) {
	t.Parallel()
	spellings := map[string][]string{}
	for _, name := range refusedCredentialPaths {
		spellings[name] = []string{name, "nested/dir/" + name, strings.ToUpper(name), name + "/inside.txt"}
	}
	for _, name := range refusedCredentialSuffixes {
		spellings[name] = []string{name, "nested/dir/" + name, strings.ToUpper(name)}
	}
	for name, spelled := range spellings {
		t.Run(name, func(t *testing.T) {
			for _, spelled := range spelled {
				_, err := selectPaths([]string{"ok.txt", spelled})
				require.ErrorContains(t, err, "reserved for credentials", spelled)
				require.ErrorContains(t, err, spelled)

				file := filepath.Join(t.TempDir(), filepath.FromSlash(spelled))
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
				require.NoError(t, os.WriteFile(file, []byte("synthetic criteria"), 0o600))
				got, err := readCriteria(file)
				require.ErrorContains(t, err, "reserved for credentials", spelled)
				assert.NotContains(t, err.Error(), "synthetic criteria")
				assert.Empty(t, got)
				require.NoError(t, os.RemoveAll(filepath.Dir(file)))
			}
		})
	}
}

func TestOrdinaryNamesStayAllowed(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		".github/workflows/ci.yml", ".github/workflows/release.yaml", ".gitlab-ci.yml", ".yarnrc.yml",
		"service-account.yaml", "id_ecdsa.pub", ".envrc.example", "app.envelope.go", ".environment.yaml",
		"docs/env.md", "secrets.json.md", "keystore.go", "jks/reader.go", ".config/hubble/config",
		".config/hub.md", "config/hub", "src/com.example.keystore/Reader.java", "a.jks/notes.md",
		"a.kdbx/notes.md", "a.ppk/notes.md", "a.tfvars.json/notes.md", "tfvars.json", "client_secret.json.md",
		"credentials.tfrc.json.example",
	} {
		t.Run(name, func(t *testing.T) {
			selected, err := selectPaths([]string{name})
			require.NoError(t, err)
			assert.Equal(t, []string{name}, selected)

			file := filepath.Join(t.TempDir(), filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
			require.NoError(t, os.WriteFile(file, []byte("Check error handling.\n"), 0o600))
			_, err = readCriteria(file)
			assert.NoError(t, err)
		})
	}
}

func TestPrepareRefusesCredentialName(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	base := g.commitNested(t, "")
	head := g.commitNested(t, base, fixtureFile{name: "deploy/Secrets.JSON", text: "synthetic-content"})
	snapshot, err := Prepare(g.dir, base, head, g.criteria, []string{"deploy/Secrets.JSON"})
	require.ErrorContains(t, err, `selected path "deploy/Secrets.JSON" has a name reserved for credentials`)
	assert.NotContains(t, err.Error(), "synthetic-content")
	assert.Equal(t, Snapshot{}, snapshot)
}

func TestEmbeddedPrivateKeys(t *testing.T) {
	t.Parallel()
	header := testKeyHeader
	words := func(kind string) string { return "-----BEGIN " + kind + "PRIVATE KEY-----" }
	pgp := "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----"
	legacy := "-----BEGIN PGP " + "SECRET KEY BLOCK-----"
	body := testKeyFiller
	type keyCase struct {
		name string
		text string
		deny bool
	}
	cases := []keyCase{
		{name: "JSON string", text: `{"private_key": "` + header + `\n` + body + `\n"}`, deny: true},
		{name: "doubly escaped", text: `{"json": "{\\"k\\": \\"` + header + `\\n` + body + `\\"}"}`, deny: true},
		{name: "escaped carriage return and tab", text: `k = "` + header + `\r\n\t` + body + `"`, deny: true},
		{name: "quoted YAML on one line", text: "key: '" + header + " " + body + "'\n", deny: true},
		{name: "quoted YAML over lines", text: "key: \"" + header + "\n\n  " + body + "\"\n", deny: true},
		{name: "source concatenation", text: `k := "` + header + `\n" +` + "\n\t\"" + body + `\n"`, deny: true},
		{name: "source list", text: `k = ["` + header + `", "` + body + `"]`, deny: true},
		{name: "backquotes", text: "k := `" + header + "` + `" + body + "`", deny: true},
		{name: "after code on the line", text: "key = \"\"\"" + header + "\n" + body, deny: true},
		{name: "backslash line continuation", text: "key: \"" + header + "\\n\\\n  " + body + "\"\n", deny: true},
		{name: "hash comment", text: "# " + header + "\n# " + body, deny: true},
		{name: "slash comment", text: "// " + header + "\n// " + body, deny: true},
		{name: "block comment", text: "/*\n * " + header + "\n * " + body + "\n */", deny: true},
		{name: "comment that mentions a header", text: "// " + header + "\n// starts a key\n"},
		{name: "RSA words", text: `"` + words("RSA ") + `\n` + body, deny: true},
		{name: "EC words", text: `"` + words("EC ") + `\n` + body, deny: true},
		{name: "OpenSSH words", text: `"` + words("OPENSSH ") + `\n` + body, deny: true},
		{name: "several words", text: `"` + words("SSH2 ENCRYPTED ") + `\n` + body, deny: true},
		{name: "PGP block", text: `"` + pgp + `\n\n` + body, deny: true},
		{name: "PGP legacy block", text: `"` + legacy + `\n\n` + body, deny: true},
		{name: "exactly twenty characters", text: `"` + header + `\n` + body[:20] + `"`, deny: true},
		{name: "plus and slash in the body", text: `"` + header + `\nNOTA+KEY/NOTA+KEY/NOTA`, deny: true},
		{name: "nineteen characters", text: `"` + header + `\n` + body[:19] + `"`},
		{name: "prose", text: "a " + header + " marker in prose\n"},
		{name: "header then code", text: `bytes.HasPrefix(line, []byte("` + header + `")) || ` + body},
		{name: "header then ellipsis", text: `"` + header + `\n...\n"`},
		{name: "public key in a string", text: `"-----BEGIN PUBLIC KEY-----\n` + body},
		{name: "certificate in a string", text: `"-----BEGIN CERTIFICATE-----\n` + body},
		{name: "public PGP block in a string", text: `"-----BEGIN PGP PUBLIC KEY BLOCK-----\n` + body},
		{name: "many headers in prose", text: strings.Repeat("see "+header+" here\n", 1000)},
		{name: "many headers then a key", text: strings.Repeat("see "+header+" here\n", 1000) + `"` + header + `\n` + body, deny: true},
	}
	cases = append(cases,
		keyCase{name: "patch that removes a key", text: "-" + header + "\n-" + body + "\n", deny: true},
		keyCase{name: "mail quote", text: "> " + header + "\n> " + body, deny: true},
		keyCase{name: "semicolon comment", text: "; " + header + "\n; " + body, deny: true},
		keyCase{name: "double dash comment", text: "-- " + header + "\n-- " + body, deny: true},
		keyCase{name: "bar margin", text: "| " + header + " |\n| " + body + " |", deny: true},
		keyCase{name: "Python bytes", text: `k = (b"` + header + `\n"` + "\n     " + `b"` + body + `\n")`, deny: true},
		keyCase{name: "Python raw bytes", text: `k = rb'` + header + `' Rb'` + body + `'`, deny: true},
		keyCase{name: "PHP join", text: `$k = "` + header + `\n" . "` + body + `";`, deny: true},
		keyCase{name: "PHP join over lines", text: "$k = '" + header + "'\n  . '" + body + "';", deny: true},
		keyCase{name: "header then a dash and prose", text: "See " + header + " - the line that opens a key\n"},
		keyCase{name: "header then a rule of dashes", text: "It starts with " + header + "\n--------------------------------\nordinary words follow the rule\n"},
		keyCase{name: "header then a full stop", text: "It starts with " + header + ". " + body},
	)
	for _, separator := range []struct{ name, text string }{
		{name: "semicolon", text: "; "},
		{name: "greater than", text: "> "},
		{name: "bar", text: "| "},
		{name: "dash", text: "- "},
		{name: "unicode line feed", text: `\u000a`},
		{name: "unicode carriage return and tab", text: `\u000D\u0009`},
		{name: "doubly escaped unicode", text: `\\U000A`},
		{name: "hex line feed", text: `\x0a`},
		{name: "hex carriage return and tab", text: `\X0D\\x09`},
		{name: "byte string prefix", text: `" b"`},
		{name: "join", text: `" . "`},
	} {
		cases = append(cases,
			keyCase{name: "twenty after " + separator.name, text: `"` + header + separator.text + body[:20], deny: true},
			keyCase{name: "nineteen after " + separator.name, text: `"` + header + separator.text + body[:19] + `"`})
	}
	// Each value is encoded here, so the tree holds neither a key nor the encoded form of one.
	encoded := func(first string) string {
		return base64.StdEncoding.EncodeToString([]byte(first + "\n" + body + "\n"))
	}
	wrapped := func(value, newline string, width int) string {
		var lines []string
		for ; len(value) > width; value = value[width:] {
			lines = append(lines, value[:width])
		}
		return "key: |" + newline + "    " + strings.Join(append(lines, value), newline+"    ") + newline
	}
	for _, key := range []struct{ name, first string }{
		{name: "PKCS8", first: header},
		{name: "RSA", first: words("RSA ")},
		{name: "EC", first: words("EC ")},
		{name: "OpenSSH", first: words("OPENSSH ")},
		{name: "longest words", first: words(strings.Repeat("X", 63) + " ")},
		{name: "PGP", first: pgp},
		{name: "PGP legacy", first: legacy},
	} {
		value := encoded(key.first)
		cases = append(cases,
			keyCase{name: "encoded " + key.name, text: "tls.key: " + value + "\n", deny: true},
			keyCase{name: "wrapped encoded " + key.name, text: wrapped(value, "\n", 20), deny: true})
	}
	cases = append(cases,
		keyCase{name: "encoded in a kubeconfig", text: "    client-key-data: " + encoded(header), deny: true},
		keyCase{name: "encoded in a string", text: `{"k":"` + encoded(header) + `"}`, deny: true},
		keyCase{name: "encoded and wrapped with carriage returns", text: wrapped(encoded(words("RSA ")), "\r\n", 64), deny: true},
		keyCase{name: "encoded header alone", text: "k: " + base64.StdEncoding.EncodeToString([]byte(header)), deny: true},
		keyCase{name: "encoded key after an encoded certificate", text: encoded("-----BEGIN CERTIFICATE-----") + "\n" + encoded(header), deny: true},
		keyCase{name: "encoded certificate", text: "tls.crt: " + encoded("-----BEGIN CERTIFICATE-----")},
		keyCase{name: "wrapped encoded certificate", text: wrapped(encoded("-----BEGIN CERTIFICATE-----"), "\n", 20)},
		keyCase{name: "encoded public key", text: "k: " + encoded("-----BEGIN PUBLIC KEY-----")},
		keyCase{name: "encoded public PGP block", text: "k: " + encoded("-----BEGIN PGP PUBLIC KEY BLOCK-----")},
		keyCase{name: "encoded header inside other text", text: "k: " + encoded("see "+header)},
		keyCase{name: "encoded start alone", text: "k: " + encoded("-----BEGIN")[:14]},
	)
	// A value may hold several PEM blocks. The pad moves the second header across the base64 groups.
	block := func(label string, size int) string {
		return "-----BEGIN " + label + "-----\n" + body[:size] + "\n-----END " + label + "-----\n"
	}
	std, raw := base64.StdEncoding.EncodeToString, base64.RawStdEncoding.EncodeToString
	for pad := range 3 {
		certificate, key := block("CERTIFICATE", 20+pad), block("PRIVATE KEY", 20)
		parameters := block("EC PARAMETERS", 8+pad) + block("EC PRIVATE KEY", 20)
		suffix := " " + strconv.Itoa(pad)
		cases = append(cases,
			keyCase{name: "encoded EC parameters then key" + suffix, text: "k: " + std([]byte(parameters)), deny: true},
			keyCase{name: "encoded certificate then key" + suffix, text: "k: " + std([]byte(certificate+key)), deny: true},
			keyCase{name: "wrapped certificate then key" + suffix, text: wrapped(std([]byte(certificate+key)), "\n", 64), deny: true},
			keyCase{name: "two encoded certificates" + suffix, text: "k: " + std([]byte(certificate+certificate))},
			keyCase{name: "unpadded values on two lines" + suffix, text: raw([]byte(certificate)) + "\n" + raw([]byte(key)), deny: true})
	}
	certificates := strings.Repeat("- "+std([]byte(block("CERTIFICATE", 20)))+"\n", 40)
	cases = append(cases, keyCase{name: "forty encoded certificates then a key",
		text: certificates + "- " + std([]byte(block("PRIVATE KEY", 20))), deny: true})
	for _, field := range []string{"Proc-Type", "DEK-Info", "Version", "Comment", "Hash", "Charset"} {
		cases = append(cases, keyCase{name: field + " field", text: `"` + header + `\n` + field + `: x\n`, deny: true})
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.deny, outgoingPrivateKey([]byte(tt.text)))

			criteria := filepath.Join(t.TempDir(), "criteria.txt")
			require.NoError(t, os.WriteFile(criteria, []byte("Check this.\n"+tt.text), 0o600))
			_, criteriaErr := readCriteria(criteria)
			if len(tt.text) >= maxCriteriaBytes {
				criteriaErr = nil // The size limit refuses it before the key check can.
			}

			g := fixture(t, "sha1", false)
			empty := g.commit(t, "")
			head := g.commit(t, empty, fixtureFile{name: "notes.txt", text: tt.text})
			_, headErr := Prepare(g.dir, empty, head, g.criteria, []string{"notes.txt"})
			// The diff carries removed text, so the base revision is checked too.
			clean := g.commit(t, head, fixtureFile{name: "notes.txt", text: "clean\n"})
			_, baseErr := Prepare(g.dir, head, clean, g.criteria, []string{"notes.txt"})
			if !tt.deny {
				require.NoError(t, criteriaErr)
				require.NoError(t, headErr)
				require.NoError(t, baseErr)
				return
			}
			if len(tt.text) < maxCriteriaBytes {
				require.ErrorContains(t, criteriaErr, "private key material")
			}
			for _, err := range []error{headErr, baseErr} {
				require.ErrorContains(t, err, `selected path "notes.txt" contains private key material`)
				assert.NotContains(t, err.Error(), "NOTA")
			}
		})
	}
}

// An older client sent these files and names, so its receipts and their saved results must still open.
func TestReceiptFromOlderClientStaysReadable(t *testing.T) {
	t.Parallel()
	quoted := `{"private_key": "` + testKeyHeader + `\n` + testKeyFiller + `\n"}`
	for _, tt := range []struct {
		name      string
		path      string
		text      string
		reasoning string
		refused   string
	}{
		{name: "key inside a string", path: "account.json", text: quoted, reasoning: "A key is committed.",
			refused: "private key material"},
		{name: "reasoning quotes a key inside a string", path: "account.json", text: quoted,
			reasoning: "The file holds " + quoted, refused: "private key material"},
		{name: "newly refused name", path: "secrets.json", text: "{}", reasoning: "The object is empty.",
			refused: "reserved for credentials"},
		{name: "newly refused suffix", path: "release.keystore", text: "synthetic", reasoning: "Check this.",
			refused: "reserved for credentials"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := fixture(t, "sha1", false)
			base := g.commit(t, "")
			head := g.commit(t, base, fixtureFile{name: tt.path, text: tt.text})
			_, err := Prepare(g.dir, base, head, g.criteria, []string{tt.path})
			require.ErrorContains(t, err, tt.refused)

			receipt := testReceipt()
			receipt.State, receipt.TaskID, receipt.ContextID = "TASK_STATE_COMPLETED", "task", "context"
			receipt.Snapshot = Snapshot{Base: base, Head: head, Paths: map[string]int{tt.path: 1}}
			receipt.Result = &Result{Base: base, Head: head, Findings: []Finding{
				{Severity: "low", Path: tt.path, Line: 1, Reasoning: tt.reasoning},
			}}
			data, err := json.Marshal(receipt)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "receipt.json")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			got, err := LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, receipt, got)
			require.NoError(t, SaveReceipt(path, got))
		})
	}
}
