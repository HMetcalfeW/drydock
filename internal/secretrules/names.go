// Package secretrules holds the rules for credential files and private keys that drydock's folder upload
// (internal/snapshot) and its pull request review client (internal/prreview) share. Nothing here logs, and
// nothing returns any part of a name or of the content it was given.
package secretrules

import (
	"cmp"
	"path"
	"strings"
)

// Rule names that the folder upload reports.
const (
	CredentialFile     = "credential-file" //nolint:gosec // a rule name, not a credential
	TerraformStateFile = "terraform-state-file"
	TerraformVarsFile  = "terraform-vars-file"
	KubeconfigFile     = "kubeconfig-file"
	KeystoreFile       = "keystore-file"
	PrivateKey         = "private-key"
)

// sentNames are the names, in lower case, that are refused for a file that is about to be sent, each with the
// rule that the folder upload reports.
var sentNames = map[string]string{
	".boto":                                CredentialFile,
	".dockercfg":                           "dockercfg-file",
	".dockerconfigjson":                    CredentialFile,
	".envrc":                               CredentialFile,
	".git-credentials":                     "git-credentials-file",
	".htpasswd":                            CredentialFile,
	".my.cnf":                              CredentialFile,
	".pgpass":                              "pgpass-file",
	".s3cfg":                               CredentialFile,
	".terraformrc":                         CredentialFile,
	".vault-token":                         CredentialFile,
	"_netrc":                               "netrc-file",
	"application_default_credentials.json": CredentialFile,
	"client_secret.json":                   CredentialFile,
	"credentials.tfrc.json":                CredentialFile,
	"id_dsa":                               "ssh-key-file",
	"id_ecdsa":                             "ssh-key-file",
	"id_ecdsa_sk":                          "ssh-key-file",
	"id_ed25519_sk":                        "ssh-key-file",
	"secret.json":                          CredentialFile,
	"secrets.json":                         CredentialFile,
	"service-account.json":                 CredentialFile,
	"service_account.json":                 CredentialFile,
	"serviceaccount.json":                  CredentialFile,
	"terraform.rc":                         CredentialFile,
}

// NameRule returns the rule that one file or directory name breaks, or "", among the names that pr-review also
// refuses when it reopens a saved receipt. name is a single name in lower case, not a path.
func NameRule(name string) string {
	switch {
	case name == "credentials.json":
		return CredentialFile
	case name == "kubeconfig":
		return KubeconfigFile
	case strings.HasSuffix(name, ".tfstate") || strings.Contains(name, ".tfstate."):
		return TerraformStateFile
	case strings.HasSuffix(name, ".tfvars"):
		return TerraformVarsFile
	}
	return ""
}

// CredentialPath reports whether a slash-separated path has one of the credential names that are refused only
// for a file that is about to be sent: the name of the file or of a directory above it, the way the file name
// ends, or a place below .config/hub. NameRule's names are not among them.
func CredentialPath(name string) bool {
	lower := strings.ToLower(name)
	for part := range strings.SplitSeq(lower, "/") {
		if sentNames[part] != "" {
			return true
		}
	}
	return suffixRule(lower) != "" || hubRule(lower) != ""
}

// FileRule returns the rule that a file's slash-separated path breaks by its name, or "". It knows the names
// of NameRule and of CredentialPath, but judges a file by its own name and not by the names of the
// directories above it, apart from .config/hub.
func FileRule(name string) string {
	lower := strings.ToLower(name)
	base := path.Base(lower)
	return cmp.Or(NameRule(base), sentNames[base], suffixRule(base), hubRule(lower))
}

// suffixRule is for names that say a kind of file by how they end. It reads the last component only: a source
// directory may carry such a suffix.
func suffixRule(lower string) string {
	switch path.Ext(lower) {
	case ".jks", ".keystore", ".kdbx", ".ppk":
		return KeystoreFile
	}
	if strings.HasSuffix(lower, ".tfvars.json") {
		return TerraformVarsFile
	}
	return ""
}

func hubRule(lower string) string {
	if strings.Contains("/"+lower+"/", "/.config/hub/") {
		return CredentialFile
	}
	return ""
}
