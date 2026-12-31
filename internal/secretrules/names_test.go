package secretrules_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
	"github.com/HMetcalfeW/drydock/internal/secretrules"
)

// sent are the names that are refused wherever they stand in a path, when a file is about to be sent.
var sent = map[string]string{ //nolint:gosec // file names and rule names, not credentials
	".boto": "credential-file", ".dockercfg": "dockercfg-file", ".dockerconfigjson": "credential-file",
	".envrc": "credential-file", ".git-credentials": "git-credentials-file", ".htpasswd": "credential-file",
	".my.cnf": "credential-file", ".pgpass": "pgpass-file", ".s3cfg": "credential-file",
	".terraformrc": "credential-file", ".vault-token": "credential-file", "_netrc": "netrc-file",
	"application_default_credentials.json": "credential-file", "client_secret.json": "credential-file",
	"credentials.tfrc.json": "credential-file", "id_dsa": "ssh-key-file", "id_ecdsa": "ssh-key-file",
	"id_ecdsa_sk": "ssh-key-file", "id_ed25519_sk": "ssh-key-file", "secret.json": "credential-file",
	"secrets.json": "credential-file", "service-account.json": "credential-file",
	"service_account.json": "credential-file", "serviceaccount.json": "credential-file",
	"terraform.rc": "credential-file",
}

// bySuffix are names that are refused by how they end, so only the last component counts.
var bySuffix = map[string]string{
	"store.jks": "keystore-file", "debug.keystore": "keystore-file", "vault.kdbx": "keystore-file",
	"a.ppk": "keystore-file", "prod.tfvars.json": "terraform-vars-file",
}

// stored are the names that pr-review refuses in saved receipts too.
var stored = map[string]string{ //nolint:gosec // file names and rule names, not credentials
	"credentials.json": "credential-file", "kubeconfig": "kubeconfig-file",
	"terraform.tfstate": "terraform-state-file", "terraform.tfstate.backup": "terraform-state-file",
	".terraform.tfstate.lock.info": "terraform-state-file", "prod.tfvars": "terraform-vars-file",
}

var ordinary = []string{
	"tfstate.md", "envrc.txt", ".envrc.example", "secrets/notes.md", "secrets", "credentials/readme.md",
	".aws/readme.md", "ca.pem", "server.key", "id_ecdsa.pub", "kubeconfig.go", "pkg/kubeconfig/loader.go",
	"prod.tfvars.example", "tfvars.json", "jks/reader.go", "a.ppk/notes.md", "keystore.go",
	".config/hubble/config", ".config/hub.md", "config/hub", ".env.example", ".env.sample", ".env.template",
	".env.dist", "",
}

// refusedBy is what the pull request review says about one selected path, through its exported function: a
// commit that does not exist stops every path that the names let through.
func refusedBy(t *testing.T, name string) string {
	t.Helper()
	commit := strings.Repeat("a", 40)
	_, err := prreview.Prepare(t.TempDir(), commit, commit, "", []string{name})
	require.Error(t, err)
	return err.Error()
}

func TestFileRule(t *testing.T) {
	t.Parallel()
	for _, names := range []map[string]string{sent, bySuffix, stored} {
		for name, rule := range names {
			t.Run(name, func(t *testing.T) {
				for _, spelled := range []string{name, "nested/dir/" + name, strings.ToUpper(name), "Nested/" + strings.ToUpper(name)} {
					assert.Equal(t, rule, secretrules.FileRule(spelled), spelled)
				}
			})
		}
	}
	for _, name := range []string{".config/hub", "home/.Config/Hub", ".config/hub/hosts"} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "credential-file", secretrules.FileRule(name))
		})
	}
	for _, name := range ordinary {
		t.Run(name+" passes", func(t *testing.T) {
			assert.Empty(t, secretrules.FileRule(name))
		})
	}
	// A file is judged by its own name, not by the name of a directory above it.
	for _, name := range []string{".envrc/inside.txt", "credentials.json/a.go", "x.tfstate/a.go"} {
		t.Run(name+" passes", func(t *testing.T) {
			assert.Empty(t, secretrules.FileRule(name))
		})
	}
}

func TestPrreviewAgreesOnEveryName(t *testing.T) {
	t.Parallel()
	var names []string
	for name := range sent {
		names = append(names, name, "nested/dir/"+name, strings.ToUpper(name), name+"/inside.txt")
	}
	for name := range bySuffix {
		names = append(names, name, "nested/dir/"+name, strings.ToUpper(name), name+"/inside.txt")
	}
	names = append(names, ".config/hub", ".config/hub/hosts")
	for name := range stored {
		names = append(names, name, "nested/"+strings.ToUpper(name))
	}
	for _, name := range append(names, ordinary...) {
		if name == "" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := refusedBy(t, name)
			assert.Equal(t, secretrules.CredentialPath(name), strings.Contains(got, "has a name reserved for credentials"), got)
			// The names that saved receipts refuse too are refused before the ones for files about to be sent.
			for part := range strings.SplitSeq(strings.ToLower(name), "/") {
				if secretrules.NameRule(part) != "" {
					assert.Contains(t, got, "must be safe repo-relative file paths")
				}
			}
		})
	}
}

func TestCredentialPath(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		".envrc": true, "a/.ENVRC/b": true, "store.jks": true, ".config/hub": true,
		// NameRule's names are refused by another check of pr-review.
		"kubeconfig": false, "terraform.tfstate": false, "credentials.json": false, "a.jks/notes.md": false,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, secretrules.CredentialPath(name))
		})
	}
}
